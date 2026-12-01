#!/usr/bin/env python3
"""prism-plugin-kiro 真实环境冒烟测试（Real_Smoke_Test，需求 22）。

通过 stdio 驱动本地构建的插件可执行文件（PluginBridge v4：每行一个 JSON，字段为 snake_case），后端是插件
自己定位的真实 kiro-cli（可用 --kiro-cli 经 PRISM_KIRO_CLI 指定）。脚本在系统临时目录新建一次性项目，依次验证
会话列表、经草稿新建会话、发送消息与流式进度、waitForRun、历史流、模型切换、推理强度（在公布推理强度选项的
模型上切换；没有推理强度的模型确认控件被省略）、模式切换（plan.set）、权限切换（permission.switch）、重命名、
工具审批（先切到 Supervised）、中断、图片附件与删除，最后关闭插件。

运行会消耗 Kiro 账户额度：每个场景至多发送 1 个 prompt，开头打印本次将发送的 prompt 总数（全部场景共 5 个）。
prompt 都很短，只让 agent 回复标记、数数、识别图片颜色，或在一次性项目目录里执行一条 echo 命令。

只用 Python 标准库，兼容 Python 3.10 及以上。用法见 --help；--list 列出场景。
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import re
import secrets
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import zlib
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, Callable, Optional

# ---------------------------------------------------------------------------
# 常量
# ---------------------------------------------------------------------------

PLUGIN_ID = "kiro"
PROTOCOL_VERSION = "4"
SOURCE_DEVICE = "real-smoke"

EXIT_OK = 0
EXIT_FAILED = 1
EXIT_USAGE = 2
EXIT_AUTH = 3
EXIT_QUOTA = 4

TERMINAL_TYPES = ("run.completed", "run.interrupted", "run.failed")
STALE_PREFIX = "control_target_stale:"
# 插件对 UsageLimitReachedError 的固定提示为“Kiro 账户本月用量已达上限，请升级套餐或下月再试”。
QUOTA_TEXT = "用量已达上限"
# 插件对认证错误的提示含“在终端运行 kiro-cli login”。
LOGIN_TEXT = "kiro-cli login"
STALE_MODEL = "prism-smoke-no-such-model"
# Hub 读取插件 stdout 的单行上限，超限会终止插件进程。
MAX_HUB_LINE = 2 * 1024 * 1024
# 会话打开与关闭的日志判定：同一行含会话 ID 与下列 ACP 方法名之一。
LEASE_RE = re.compile(r"(?<![\w./-])session/(new|load|close)(?![\w/-])")
KIRO_STDERR_MSG = "Kiro CLI 诊断输出"

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(SCRIPT_DIR)

EPILOG = """\
场景与 prompt：
  用 --list 查看场景、依赖与每个场景的 prompt 数；--only 只运行指定场景，并自动带上它依赖的场景。

隐私与清理：
  - 只操作本次在一次性项目目录中创建的会话（按会话 ID 与工作目录识别），结束时（包括失败与 Ctrl+C）删除
    这些会话，再删除一次性项目目录；插件进程退出或无响应时，重启一个插件进程完成删除。
  - 协议帧、插件 stderr 日志与检查记录写入 --output-dir（必须在插件仓库之外）；会话列表中不属于本次运行的
    会话，其标题与工作目录在记录中替换为占位值。控制台不打印本机路径、邮箱与会话正文。

插件日志约定（用于确认插件用完会话后关闭了它）：
  插件每次对会话调用 session/new、session/load 或 session/close 后，在 stderr 写一条同时含该会话 ID 与该
  方法名的日志，例如：msg=已关闭会话 method=session/close session_id=sess_<uuid>。某会话最近一条这类日志
  为 session/close 即视为已关闭；Turn 结束、每次读取与每个切换动作之后都必须出现。

退出码：0 全部通过；1 有场景失败或清理未完成；2 参数错误；3 Kiro CLI 需要登录；4 Kiro 账户额度用尽。
"""


# ---------------------------------------------------------------------------
# 控制台输出与脱敏
# ---------------------------------------------------------------------------


class ConsoleRedactor:
    """控制台输出脱敏：本机路径换成占位符，邮箱换成 <邮箱>，冒烟创建的会话 ID 换成别名。"""

    _EMAIL = re.compile(r"[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}")

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._items: list[tuple[str, str]] = []
        self._compiled: list[tuple[Any, str]] = []

    def add(self, needle: str, placeholder: str, path: bool = True) -> None:
        """登记一个需要替换的字符串；path 为 True 时同时登记正斜杠、反斜杠与 JSON 转义后的写法。"""
        if not needle or len(needle) < 3:
            return
        variants = {needle}
        if path:
            variants |= {
                needle.replace("\\", "/"),
                needle.replace("/", "\\"),
                needle.replace("\\", "\\\\"),
            }
        flags = re.IGNORECASE if os.name == "nt" else 0
        with self._lock:
            known = {item[0] for item in self._items}
            for variant in variants:
                if variant not in known:
                    self._items.append((variant, placeholder))
            self._items.sort(key=lambda item: len(item[0]), reverse=True)
            self._compiled = [(re.compile(re.escape(v), flags), p) for v, p in self._items]

    def __call__(self, text: str) -> str:
        with self._lock:
            compiled = list(self._compiled)
        for pattern, placeholder in compiled:
            text = pattern.sub(lambda _m, p=placeholder: p, text)
        return self._EMAIL.sub("<邮箱>", text)


REDACT = ConsoleRedactor()
_PRINT_LOCK = threading.Lock()


def say(message: str) -> None:
    """向控制台输出一行中文进度（先经 REDACT 脱敏）。"""
    line = "[real-smoke %s] %s" % (time.strftime("%H:%M:%S"), REDACT(message))
    with _PRINT_LOCK:
        print(line, flush=True)


def clip(text: str, limit: int = 300) -> str:
    """把一段文本压成单行并截断，只用于控制台中的错误说明。"""
    text = " ".join(str(text).split())
    return text if len(text) <= limit else text[: limit - 1] + "…"


# ---------------------------------------------------------------------------
# 异常
# ---------------------------------------------------------------------------


class SmokeError(Exception):
    """场景无法继续时抛出，消息为中文说明。"""


class CheckFailed(SmokeError):
    pass


class ScenarioTimeout(SmokeError):
    pass


class RpcTimeout(SmokeError):
    pass


class PluginExited(SmokeError):
    pass


class AuthRequired(SmokeError):
    pass


class QuotaExhausted(SmokeError):
    pass


class RpcError(SmokeError):
    def __init__(self, method: str, code: str, message: str) -> None:
        super().__init__("%s 返回错误（%s）：%s" % (method, code or "无错误码", clip(message)))
        self.method = method
        self.code = code
        self.message = message


# ---------------------------------------------------------------------------
# 通用小工具
# ---------------------------------------------------------------------------


def as_dict(value: Any) -> dict:
    return value if isinstance(value, dict) else {}


def as_list(value: Any) -> list:
    return value if isinstance(value, list) else []


def text_of(value: Any) -> str:
    return value if isinstance(value, str) else ""


def nonempty(value: Any) -> bool:
    return bool(value) and isinstance(value, (list, dict, str))


def utc_now() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def norm_path(path: str) -> str:
    """规范化路径用于比较：展开 Windows 短文件名、统一分隔符与大小写。"""
    if not path:
        return ""
    try:
        path = os.path.realpath(path)
    except (OSError, ValueError):
        path = os.path.abspath(path)
    return os.path.normcase(os.path.normpath(path))


def same_path(a: Any, b: Any) -> bool:
    return bool(a) and bool(b) and isinstance(a, str) and isinstance(b, str) and norm_path(a) == norm_path(b)


def is_within(root: str, target: str) -> bool:
    root_n, target_n = norm_path(root), norm_path(target)
    try:
        return os.path.commonpath([root_n, target_n]) == root_n
    except ValueError:
        return False


def find_repo_roots() -> list[str]:
    """返回插件仓库根目录（脚本所在仓库，以及从当前目录向上找到的含 go.mod 的目录）。"""
    roots = []
    if os.path.isfile(os.path.join(REPO_ROOT, "go.mod")):
        roots.append(REPO_ROOT)
    directory = os.getcwd()
    while True:
        if os.path.isfile(os.path.join(directory, "go.mod")):
            roots.append(directory)
            break
        parent = os.path.dirname(directory)
        if parent == directory:
            break
        directory = parent
    return roots


def make_png(width: int, height: int, rgb: tuple[int, int, int]) -> bytes:
    """生成纯色 RGB PNG（只用 zlib 与 struct）。"""

    def chunk(tag: bytes, data: bytes) -> bytes:
        body = tag + data
        return struct.pack(">I", len(data)) + body + struct.pack(">I", zlib.crc32(body) & 0xFFFFFFFF)

    row = b"\x00" + bytes(rgb) * width
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", zlib.compress(row * height, 9))
        + chunk(b"IEND", b"")
    )


def opt_key(item: Any) -> str:
    """控件取值或选项的标识：优先 target.option_id，其次 id、key、value、display_name、label。"""
    if isinstance(item, str):
        return item.strip()
    if not isinstance(item, dict):
        return ""
    target = item.get("target")
    if isinstance(target, dict) and text_of(target.get("option_id")).strip():
        return text_of(target.get("option_id")).strip()
    for key in ("id", "key", "value", "display_name", "displayName", "label"):
        value = text_of(item.get(key)).strip()
        if value:
            return value
    return ""


def opt_target(item: Any) -> dict:
    """切换动作的 target：选项自带的 target，没有时用 {"option_id": 选项标识}。"""
    target = as_dict(item).get("target")
    if isinstance(target, dict) and text_of(target.get("option_id")).strip():
        return {"option_id": text_of(target.get("option_id")).strip()}
    return {"option_id": opt_key(item)}


def action_ids(snapshot: Any) -> set[str]:
    out = set()
    for action in as_list(as_dict(snapshot).get("actions")):
        if isinstance(action, dict) and text_of(action.get("id")):
            out.add(text_of(action.get("id")).strip().lower())
    return out


def plan_action(snapshot: Any) -> Optional[dict]:
    """plan_mode 中可用的 plan.set 动作的 target（{"enabled": bool}），没有时返回 None。"""
    plan = as_dict(snapshot).get("plan_mode")
    if not isinstance(plan, dict):
        return None
    for action in as_list(plan.get("actions")):
        if not isinstance(action, dict) or text_of(action.get("id")).strip().lower() != "plan.set":
            continue
        if action.get("available") is False:
            continue
        target = as_dict(action.get("target"))
        if isinstance(target.get("enabled"), bool):
            return {"enabled": target["enabled"]}
    return None


def error_code(frame: Any) -> str:
    return text_of(as_dict(as_dict(frame).get("error")).get("code"))


def error_message(frame: Any) -> str:
    return text_of(as_dict(as_dict(frame).get("error")).get("message"))


def is_stale(frame: Any) -> bool:
    return not as_dict(frame).get("ok") and error_message(frame).strip().startswith(STALE_PREFIX)


def plugin_event_of(frame: Any) -> Optional[tuple[str, dict]]:
    """plugin.event 帧中的（订阅 ID，事件），不是该类帧时返回 None。"""
    frame = as_dict(frame)
    if frame.get("event") != "plugin.event":
        return None
    payload = as_dict(frame.get("payload"))
    event = payload.get("event")
    if not isinstance(event, dict):
        return None
    return text_of(payload.get("subscription_id")), event


def history_event_of(frame: Any, stream_id: str) -> Optional[dict]:
    """属于 stream_id 的 history.stream 事件载荷，不是时返回 None。"""
    frame = as_dict(frame)
    if frame.get("event") != "history.stream":
        return None
    payload = as_dict(frame.get("payload"))
    if text_of(payload.get("stream_id")) != stream_id:
        return None
    return payload


def ev_payload(event: Any) -> dict:
    return as_dict(as_dict(event).get("payload"))


def ev_session_id(event: Any) -> str:
    payload = ev_payload(event)
    for value in (
        payload.get("session_id"),
        as_dict(payload.get("native_session")).get("native_session_id"),
        as_dict(payload.get("session_hint")).get("native_session_id"),
    ):
        if text_of(value):
            return text_of(value)
    return ""


def ev_run_id(event: Any) -> str:
    return text_of(ev_payload(event).get("run_id"))


def turn_text(turn: Any, role: str) -> str:
    parts = []
    for message in as_list(as_dict(turn).get("messages")):
        if isinstance(message, dict) and text_of(message.get("role")).lower() == role:
            parts.append(text_of(message.get("content")))
    return "\n".join(parts)


def mentions_red(text: str) -> bool:
    """回复是否说出红色：英文按整词匹配（长回复中的 hundred、required 一类词不算），中文含“红”即可。"""
    return bool(re.search(r"\bred\b", text, re.IGNORECASE)) or "红" in text


# 设计文档 Manifest 一节的 capabilities，读不到 Manifest 时使用。
DESIGN_CAPABILITIES = {
    "native_visible_input": True, "native_visible_output": True, "can_attach_session": True,
    "can_start_session_with_message": True, "can_open_draft": True, "can_list_sessions": True,
    "can_read_history": True, "can_interrupt": True, "can_approval": True, "can_forward_sync": True,
    "can_reverse_sync": True, "can_plugin_wide_watch": False, "can_wait_run": True, "can_read_status": False,
    "can_control_session": True,
}


def read_manifest_capabilities() -> dict:
    """读取仓库 pluginbridge-plugin.yaml 中 capabilities 段的布尔值（只解析“键: true/false”这种简单行）。"""
    try:
        with open(os.path.join(REPO_ROOT, "pluginbridge-plugin.yaml"), encoding="utf-8") as f:
            lines = f.read().splitlines()
    except OSError:
        return {}
    out: dict[str, bool] = {}
    inside = False
    for line in lines:
        if re.match(r"^capabilities:\s*(#.*)?$", line):
            inside = True
            continue
        if inside:
            if line.strip() == "" or line.lstrip().startswith("#"):
                continue
            if not line[:1].isspace():
                break
            match = re.match(r"^\s+([a-z_]+):\s*(true|false)\s*(#.*)?$", line)
            if match:
                out[match.group(1)] = match.group(2) == "true"
    return out


def hint_meta(hint: Any, key: str) -> str:
    """会话列表条目 metadata 中的值；线上键为 snake_case（agentMode 写作 agent_mode）。"""
    metadata = as_dict(as_dict(hint).get("metadata"))
    snake = re.sub(r"(?<=[a-z])([A-Z])", lambda m: "_" + m.group(1).lower(), key)
    return text_of(metadata.get(snake)) or text_of(metadata.get(key))


# ---------------------------------------------------------------------------
# 输出目录中的记录
# ---------------------------------------------------------------------------


class Recorder:
    """把检查结果写入输出目录的 checks.jsonl；其余文件由各组件自己写。"""

    def __init__(self, out_dir: str) -> None:
        self.out_dir = out_dir
        self._lock = threading.Lock()
        self._checks = open(self.path("checks.jsonl"), "a", encoding="utf-8")

    def path(self, name: str) -> str:
        return os.path.join(self.out_dir, name)

    def check(self, scenario: str, level: str, message: str) -> None:
        # 检查记录与 summary.json 供任务 33.2 整理 docs/SMOKE-<日期>.md，写入前同样脱敏。
        line = json.dumps({"time": utc_now(), "scenario": scenario, "level": level, "message": REDACT(message)},
                          ensure_ascii=False)
        with self._lock:
            self._checks.write(line + "\n")
            self._checks.flush()

    def write_json(self, name: str, value: Any) -> None:
        with open(self.path(name), "w", encoding="utf-8") as f:
            json.dump(value, f, ensure_ascii=False, indent=2)
            f.write("\n")

    def close(self) -> None:
        with self._lock:
            self._checks.close()


# ---------------------------------------------------------------------------
# 插件 stderr 中的会话打开与关闭记录
# ---------------------------------------------------------------------------


class LeaseTracker:
    """保存插件 stderr 的每一行，按“插件日志约定”判断某个会话何时被打开、何时被关闭。"""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._lines: list[str] = []

    def feed(self, line: str) -> None:
        with self._lock:
            self._lines.append(line)

    def mark(self) -> int:
        with self._lock:
            return len(self._lines)

    def _since(self, since: int) -> list[str]:
        with self._lock:
            return self._lines[since:]

    @staticmethod
    def _kind(line: str) -> str:
        if KIRO_STDERR_MSG in line:
            return ""
        matches = LEASE_RE.findall(line)
        if not matches:
            return ""
        return "close" if matches[-1] == "close" else "open"

    def kinds(self, session_id: str, since: int) -> list[str]:
        """since 之后该会话的打开（open）与关闭（close）记录，按出现顺序。"""
        out = []
        for line in self._since(since):
            if session_id and session_id in line:
                kind = self._kind(line)
                if kind:
                    out.append(kind)
        return out

    def opens_any(self, since: int) -> int:
        """since 之后任意会话的打开记录数。"""
        return sum(1 for line in self._since(since) if self._kind(line) == "open")


# ---------------------------------------------------------------------------
# 插件进程与 PluginBridge 线协议
# ---------------------------------------------------------------------------


def plugin_command(path: str) -> list[str]:
    """启动插件的命令行（插件可执行文件不带参数）。"""
    return [path]


class Pending:
    """一个已发出、尚未收到响应的请求。"""

    def __init__(self, plugin: "PluginProcess", request_id: str, method: str) -> None:
        self.plugin = plugin
        self.request_id = request_id
        self.method = method

    def done(self) -> bool:
        with self.plugin.cond:
            return self.request_id in self.plugin.responses

    def wait(self, timeout: float) -> dict:
        plugin = self.plugin
        deadline = time.monotonic() + max(0.0, timeout)
        with plugin.cond:
            while True:
                if self.request_id in plugin.responses:
                    return plugin.responses.pop(self.request_id)
                if plugin.exited:
                    raise PluginExited("插件进程已退出，%s 没有收到响应" % self.method)
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    plugin.abandoned.add(self.request_id)
                    raise RpcTimeout("%s 在 %.0f 秒内没有响应" % (self.method, timeout))
                plugin.cond.wait(min(remaining, 0.5))


class PluginProcess:
    """以子进程运行插件：一个线程读 stdout（响应与事件），一个线程读 stderr（日志）。

    stdout 的每一行都写入 plugin-frames-<序号>.jsonl；不是 JSON 对象的行、超过 2 MiB 的行记为协议违规。
    """

    def __init__(self, argv: list[str], env: dict, cwd: str, index: int, recorder: Recorder,
                 is_own_hint: Callable[[dict], bool]) -> None:
        self.index = index
        self.is_own_hint = is_own_hint
        self.lease = LeaseTracker()
        self.cond = threading.Condition()
        self.responses: dict[str, dict] = {}
        self.methods: dict[str, str] = {}
        self.abandoned: set[str] = set()
        self.events: list[dict] = []
        self.raw_lines: list[str] = []
        self.violations: list[str] = []
        self.exited = False
        self._seq = 0
        self._write_lock = threading.Lock()
        self._file_lock = threading.Lock()
        self._t0 = time.monotonic()
        self._frames = open(recorder.path("plugin-frames-%d.jsonl" % index), "a", encoding="utf-8")
        self._stderr_log = open(recorder.path("plugin-stderr-%d.log" % index), "a", encoding="utf-8")
        kwargs: dict[str, Any] = {}
        if os.name == "nt":
            # 新进程组不接收控制台的 Ctrl+C，脚本被中断时插件仍可用于清理。
            kwargs["creationflags"] = getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)
        else:
            kwargs["start_new_session"] = True
        self.proc = subprocess.Popen(
            argv,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            cwd=cwd,
            env=env,
            **kwargs,
        )
        self._threads = [
            threading.Thread(target=self._read_stdout, name="plugin-stdout", daemon=True),
            threading.Thread(target=self._read_stderr, name="plugin-stderr", daemon=True),
        ]
        for thread in self._threads:
            thread.start()

    # -- 记录 ---------------------------------------------------------------

    def _record(self, direction: str, frame: Any) -> None:
        entry = {"t": round(time.monotonic() - self._t0, 3), "dir": direction, "frame": frame}
        with self._file_lock:
            if not self._frames.closed:
                self._frames.write(json.dumps(entry, ensure_ascii=False) + "\n")
                self._frames.flush()

    def _sanitize_list(self, frame: dict) -> dict:
        """会话列表中不属于本次运行的会话，标题与工作目录换成占位值后再写入记录。"""
        payload = frame.get("payload")
        if not isinstance(payload, list):
            return frame
        items = []
        for hint in payload:
            if isinstance(hint, dict) and not self.is_own_hint(hint):
                hint = dict(hint)
                if "title" in hint:
                    hint["title"] = "<其他会话的标题已省略>"
                if "cwd" in hint:
                    hint["cwd"] = "<其他会话的目录已省略>"
            items.append(hint)
        copy = dict(frame)
        copy["payload"] = items
        return copy

    def violation(self, message: str) -> None:
        with self.cond:
            self.violations.append(message)

    # -- 读取线程 -------------------------------------------------------------

    def _read_stdout(self) -> None:
        stream = self.proc.stdout
        try:
            while True:
                raw = stream.readline()
                if not raw:
                    break
                if len(raw) >= MAX_HUB_LINE:
                    self.violation("插件 stdout 出现不小于 2 MiB 的行（%d 字节），Hub 会因此终止插件" % len(raw))
                text = raw.decode("utf-8", errors="replace").rstrip("\r\n")
                with self.cond:
                    self.raw_lines.append(text)
                try:
                    frame = json.loads(text)
                except ValueError:
                    self.violation("插件 stdout 出现无法解析为 JSON 的行（stdout 只能写 PluginBridge 消息）")
                    self._record("recv-invalid", text[:2000])
                    continue
                if not isinstance(frame, dict):
                    self.violation("插件 stdout 出现不是 JSON 对象的行")
                    self._record("recv-invalid", text[:2000])
                    continue
                if "event" in frame:
                    self._record("recv", frame)
                    with self.cond:
                        self.events.append(frame)
                        self.cond.notify_all()
                elif "id" in frame:
                    request_id = str(frame.get("id"))
                    method = self.methods.get(request_id, "")
                    if method == "adapter.listSessions" and frame.get("ok"):
                        self._record("recv", self._sanitize_list(frame))
                    else:
                        self._record("recv", frame)
                    with self.cond:
                        if request_id in self.abandoned:
                            self.abandoned.discard(request_id)
                        elif request_id in self.methods:
                            self.responses[request_id] = frame
                        else:
                            self.violations.append("插件返回了未知请求 ID 的响应")
                        self.cond.notify_all()
                else:
                    self.violation("插件 stdout 出现既不是响应也不是事件的 JSON 行")
                    self._record("recv-invalid", frame)
        except (OSError, ValueError):
            pass
        finally:
            with self.cond:
                self.exited = True
                self.cond.notify_all()

    def _read_stderr(self) -> None:
        stream = self.proc.stderr
        try:
            for raw in iter(stream.readline, b""):
                line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
                self.lease.feed(line)
                with self._file_lock:
                    if not self._stderr_log.closed:
                        self._stderr_log.write(line + "\n")
                        self._stderr_log.flush()
        except (OSError, ValueError):
            pass

    # -- 请求与事件 -----------------------------------------------------------

    def request(self, method: str, params: Any = None) -> Pending:
        with self.cond:
            if self.exited:
                raise PluginExited("插件进程已退出，无法发送 %s" % method)
            self._seq += 1
            request_id = "%d-%d" % (self.index, self._seq)
            self.methods[request_id] = method
        frame = {"id": request_id, "method": method, "params": params if params is not None else {}}
        self._record("send", frame)
        data = (json.dumps(frame, ensure_ascii=False, separators=(",", ":")) + "\n").encode("utf-8")
        try:
            with self._write_lock:
                self.proc.stdin.write(data)
                self.proc.stdin.flush()
        except (OSError, ValueError) as exc:
            raise PluginExited("无法写入插件 stdin（%s）" % type(exc).__name__)
        return Pending(self, request_id, method)

    def event_mark(self) -> int:
        with self.cond:
            return len(self.events)

    def raw_mark(self) -> int:
        with self.cond:
            return len(self.raw_lines)

    def events_since(self, since: int) -> list[dict]:
        with self.cond:
            return list(self.events[since:])

    def raw_since(self, since: int) -> list[str]:
        with self.cond:
            return list(self.raw_lines[since:])

    def wait_event(self, predicate: Callable[[dict], bool], timeout: float, since: int = 0) -> Optional[dict]:
        """等待 since 之后第一个满足 predicate 的事件帧；超时返回 None，插件退出时抛出 PluginExited。"""
        deadline = time.monotonic() + max(0.0, timeout)
        index = since
        with self.cond:
            while True:
                while index < len(self.events):
                    frame = self.events[index]
                    index += 1
                    try:
                        if predicate(frame):
                            return frame
                    except (KeyError, TypeError, AttributeError, ValueError):
                        continue
                if self.exited:
                    raise PluginExited("插件进程已退出")
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return None
                self.cond.wait(min(remaining, 0.5))

    def alive(self) -> bool:
        with self.cond:
            return not self.exited and self.proc.poll() is None

    def shutdown(self, grace: float = 10.0) -> Optional[float]:
        """关闭 stdin 并等待插件退出；返回退出耗时（秒），grace 内未退出则强制结束并返回 None。"""
        start = time.monotonic()
        try:
            self.proc.stdin.close()
        except (OSError, ValueError):
            pass
        elapsed: Optional[float]
        try:
            self.proc.wait(timeout=grace)
            elapsed = time.monotonic() - start
        except subprocess.TimeoutExpired:
            elapsed = None
            self.kill()
        for thread in self._threads:
            thread.join(timeout=5)
        with self._file_lock:
            self._frames.close()
            self._stderr_log.close()
        return elapsed

    def kill(self) -> None:
        try:
            self.proc.kill()
        except OSError:
            pass
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            pass


# ---------------------------------------------------------------------------
# 运行上下文
# ---------------------------------------------------------------------------


class Context:
    """一次冒烟运行的共享状态：插件进程、一次性项目、本次创建的会话与 Turn。"""

    def __init__(self, args: argparse.Namespace, recorder: Recorder, out_dir: str, project_dir: str,
                 plugin_path: str, env: dict) -> None:
        self.args = args
        self.recorder = recorder
        self.out_dir = out_dir
        self.project_dir = project_dir
        self.plugin_path = plugin_path
        self.env = env
        self.scale = float(args.timeout_scale)
        self.tag = secrets.token_hex(3).upper()
        self.plugin: Optional[PluginProcess] = None
        self.plugin_count = 0
        self.violations: list[str] = []
        self.session: Optional[dict] = None  # 测试会话的 NativeSession（startDraftWithMessage 返回值）
        self.sid = ""
        self.own_ids: list[str] = []
        self.deleted: set[str] = set()
        self.aliases: dict[str, str] = {}
        self.baseline_ids: Optional[set[str]] = None
        self.catalog_seen = False
        self.sub_id = "smoke-sub-%s" % self.tag
        self.subscribed = False
        self.runs: dict[str, dict] = {}
        self.prompts_sent = 0
        self.quota_exhausted = False
        self.auth_required = False
        self.kiro_version = ""

    # -- 插件进程 -------------------------------------------------------------

    def start_plugin(self) -> PluginProcess:
        self.plugin_count += 1
        self.plugin = PluginProcess(
            plugin_command(self.plugin_path), self.env, self.out_dir, self.plugin_count, self.recorder, self.is_own_hint
        )
        self.subscribed = False
        return self.plugin

    def stop_plugin(self, grace: float = 10.0) -> Optional[float]:
        plugin, self.plugin = self.plugin, None
        if plugin is None:
            return None
        elapsed = plugin.shutdown(grace)
        self.violations.extend(plugin.violations)
        return elapsed

    def restart_plugin(self) -> PluginProcess:
        say("重启插件进程（第 %d 个）用于继续清理" % (self.plugin_count + 1))
        if self.plugin is not None:
            self.plugin.kill()
            self.stop_plugin(grace=1.0)
        return self.start_plugin()

    # -- 会话与 Turn ----------------------------------------------------------

    def register_session(self, sid: str) -> str:
        if sid and sid not in self.own_ids:
            self.own_ids.append(sid)
            alias = "会话%d" % len(self.own_ids)
            self.aliases[sid] = alias
            REDACT.add(sid, "<%s>" % alias, path=False)
        return self.aliases.get(sid, "会话")

    def is_own_hint(self, hint: dict) -> bool:
        sid = text_of(hint.get("native_session_id"))
        return sid in self.aliases or same_path(hint.get("cwd"), self.project_dir)

    def session_obj(self, sid: str) -> dict:
        if self.session and text_of(self.session.get("native_session_id")) == sid:
            return self.session
        return {"plugin_id": PLUGIN_ID, "native_session_id": sid, "native_thread_id": sid, "cwd": self.project_dir}

    def marker(self, name: str) -> str:
        return "PRISM_SMOKE_%s_%s" % (self.tag, name)

    def message(self, message_id: str, text: str, attachments: Optional[list] = None) -> dict:
        msg = {
            "prism_message_id": message_id,
            "text": text,
            "source_device": SOURCE_DEVICE,
            "timestamp": utc_now(),
            "metadata": {"request_id": message_id},
        }
        if attachments:
            msg["attachments"] = attachments
        return msg

    def track_run(self, run_id: str, sid: str, marker: str, scenario: str) -> None:
        self.runs[run_id] = {"sid": sid, "marker": marker, "scenario": scenario, "terminal": None, "order": len(self.runs)}

    def record_terminal(self, run_id: str, event: dict) -> None:
        if run_id in self.runs and isinstance(event, dict) and event.get("type") in TERMINAL_TYPES:
            self.runs[run_id]["terminal"] = event

    def last_run_id(self, sid: str) -> str:
        runs = [(info["order"], run_id) for run_id, info in self.runs.items() if info["sid"] == sid]
        return max(runs)[1] if runs else ""

    def completed_markers(self, sid: str) -> list[str]:
        """该会话中以 run.completed 结束、带标记的 Turn 的标记，按发送顺序。"""
        items = sorted(self.runs.values(), key=lambda info: info["order"])
        return [
            info["marker"]
            for info in items
            if info["sid"] == sid and info["marker"] and as_dict(info["terminal"]).get("type") == "run.completed"
        ]

    def unfinished_runs(self, sid: str) -> list[str]:
        return [run_id for run_id, info in self.runs.items() if info["sid"] == sid and info["terminal"] is None]

    def scan_terminals(self) -> None:
        """从订阅收到的事件中补记各 Turn 的终态。"""
        if self.plugin is None:
            return
        for frame in self.plugin.events_since(0):
            item = plugin_event_of(frame)
            if item and item[1].get("type") in TERMINAL_TYPES:
                run_id = ev_run_id(item[1])
                if run_id in self.runs and self.runs[run_id]["terminal"] is None:
                    self.record_terminal(run_id, item[1])


# ---------------------------------------------------------------------------
# 带期限的操作与检查
# ---------------------------------------------------------------------------


class Ops:
    """在一个期限内调用插件的方法。期限到达后，任何等待都抛出 ScenarioTimeout。"""

    name = "清理"

    def __init__(self, ctx: Context, timeout: float) -> None:
        self.ctx = ctx
        self.timeout = timeout
        self.deadline = time.monotonic() + timeout

    @property
    def plugin(self) -> PluginProcess:
        if self.ctx.plugin is None:
            raise PluginExited("插件进程未运行")
        return self.ctx.plugin

    def budget(self, want: float) -> float:
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise ScenarioTimeout("超过本场景的时限（%.0f 秒）" % self.timeout)
        return max(0.05, min(want, remaining))

    def rpc(self, method: str, params: Any = None, timeout: float = 40.0) -> dict:
        """发出 adapter.<method> 并返回响应帧（含 ok、payload 与 error）。"""
        pending = self.plugin.request("adapter." + method, params)
        return pending.wait(self.budget(timeout))

    def rpc_ok(self, method: str, params: Any = None, timeout: float = 40.0) -> Any:
        """发出请求并要求 ok 为 true，返回 payload；认证与额度错误分别抛出 AuthRequired 与 QuotaExhausted。"""
        frame = self.rpc(method, params, timeout)
        if frame.get("ok"):
            return frame.get("payload")
        message = error_message(frame)
        if LOGIN_TEXT in message:
            raise AuthRequired("Kiro CLI 需要登录：%s" % clip(message))
        if QUOTA_TEXT in message:
            raise QuotaExhausted("Kiro 账户额度用尽：%s" % clip(message))
        raise RpcError(method, error_code(frame), message)

    def wait_event(self, predicate: Callable[[dict], bool], timeout: float, since: int) -> Optional[dict]:
        return self.plugin.wait_event(predicate, self.budget(timeout), since)

    def sleep(self, seconds: float) -> None:
        time.sleep(self.budget(seconds))

    # 清理时的检查只记录、不打印通过项。
    def check(self, ok: bool, message: str) -> bool:
        if not ok:
            say("  清理：%s" % message)
        return bool(ok)

    def warn(self, message: str) -> None:
        say("  清理提示：%s" % message)

    def info(self, message: str) -> None:
        pass


class Step(Ops):
    """一个场景的执行：带期限的操作，加上检查记录（失败项、提示项）与 prompt 计数。"""

    def __init__(self, ctx: Context, scenario: "Scenario") -> None:
        super().__init__(ctx, scenario.timeout * ctx.scale)
        self.scenario = scenario
        self.name = scenario.name
        self.failures: list[str] = []
        self.warnings: list[str] = []
        self.prompts = 0

    def check(self, ok: bool, message: str) -> bool:
        level = "pass" if ok else "fail"
        self.ctx.recorder.check(self.name, level, message)
        if ok:
            say("  通过：%s" % message)
        else:
            self.failures.append(message)
            say("  失败：%s" % message)
        return bool(ok)

    def require(self, ok: bool, message: str) -> None:
        if not self.check(ok, message):
            raise CheckFailed(message)

    def warn(self, message: str) -> None:
        self.warnings.append(message)
        self.ctx.recorder.check(self.name, "warn", message)
        say("  提示：%s" % message)

    def info(self, message: str) -> None:
        self.ctx.recorder.check(self.name, "info", message)
        say("  说明：%s" % message)

    def before_prompt(self) -> None:
        """发送 prompt 之前调用：保证每个场景发送的 prompt 不超过声明的数量。"""
        if self.ctx.quota_exhausted:
            raise QuotaExhausted("Kiro 账户额度已用尽，不再发送 prompt")
        if self.prompts >= self.scenario.prompts:
            raise CheckFailed("脚本错误：场景 %s 试图发送超过 %d 个 prompt" % (self.name, self.scenario.prompts))
        self.prompts += 1
        self.ctx.prompts_sent += 1


# ---------------------------------------------------------------------------
# 场景注册
# ---------------------------------------------------------------------------


@dataclass
class Scenario:
    name: str
    title: str
    prompts: int
    deps: tuple
    timeout: float
    func: Callable[[Step], None]


SCENARIOS: list[Scenario] = []


def scenario(name: str, title: str, prompts: int = 0, deps: tuple = ("probe",), timeout: float = 60.0):
    def register(func: Callable[[Step], None]) -> Callable[[Step], None]:
        SCENARIOS.append(Scenario(name, title, prompts, tuple(deps), timeout, func))
        return func

    return register


def resolve_plan(selected: list[str]) -> list[Scenario]:
    """选中的场景加上它们依赖的场景，按注册顺序返回。"""
    by_name = {sc.name: sc for sc in SCENARIOS}
    needed: set[str] = set()

    def visit(name: str) -> None:
        if name in needed:
            return
        needed.add(name)
        for dep in by_name[name].deps:
            visit(dep)

    for name in selected:
        visit(name)
    return [sc for sc in SCENARIOS if sc.name in needed]


# ---------------------------------------------------------------------------
# 场景共用的步骤
# ---------------------------------------------------------------------------


def wait_probe_ready(ops: Ops, timeout: float) -> dict:
    """反复调用 probe，直到 Available 为 true 且诊断为 ready；返回 Capability。"""
    end = time.monotonic() + timeout
    slowest = 0.0
    while True:
        start = time.monotonic()
        cap = as_dict(ops.rpc_ok("probe", {}, timeout=15))
        slowest = max(slowest, time.monotonic() - start)
        diag = as_dict(cap.get("diagnostics"))
        state, code = text_of(diag.get("state")), text_of(diag.get("code"))
        if cap.get("available") is True and state == "ready":
            ops.check(slowest <= 10.0, "probe 每次都在 10 秒内返回（最慢 %.1f 秒）" % slowest)
            return cap
        if state == "needs_configuration" or code == "authentication_required":
            raise AuthRequired("Kiro CLI 需要登录（%s）：%s" % (code, clip(text_of(diag.get("summary")))))
        if state in ("not_installed", "incompatible"):
            raise CheckFailed(
                "Kiro CLI 不可用（%s/%s）：%s %s"
                % (state, code, clip(text_of(diag.get("summary"))), clip(text_of(diag.get("detail"))))
            )
        if time.monotonic() >= end:
            raise CheckFailed(
                "probe 在 %.0f 秒内没有就绪（最后状态 %s/%s：%s）"
                % (timeout, state or "无", code or "无", clip(text_of(cap.get("unavailable_reason"))))
            )
        ops.sleep(1.0)


def check_terminal_event(step: Ops, event: dict, run_id: str, sid: str) -> None:
    payload = ev_payload(event)
    step.check(text_of(payload.get("run_id")) == run_id, "终态事件的 payload.run_id 为该 Turn 的 Run_ID")
    step.check(ev_session_id(event) == sid, "终态事件的 payload 标明所属会话（session_id）")
    step.check(isinstance(payload.get("native_session"), dict), "终态事件的 payload 带 native_session")
    if not isinstance(payload.get("session_hint"), dict):
        step.warn("终态事件的 payload 没有 session_hint（设计要求 run.* 事件带 session_hint）")


def handle_terminal(ctx: Context, run_id: str, frame: dict) -> dict:
    """处理 waitForRun 的响应帧：记录终态，识别额度用尽与认证错误。"""
    if not frame.get("ok"):
        message = error_message(frame)
        if LOGIN_TEXT in message:
            raise AuthRequired("Kiro CLI 需要登录：%s" % clip(message))
        raise RpcError("waitForRun", error_code(frame), message)
    event = as_dict(frame.get("payload"))
    if run_id:
        ctx.record_terminal(run_id, event)
    summary = text_of(event.get("summary"))
    if event.get("type") == "run.failed":
        if QUOTA_TEXT in summary:
            ctx.quota_exhausted = True
            raise QuotaExhausted("Turn 因 Kiro 账户额度用尽而失败：%s" % clip(summary))
        if LOGIN_TEXT in summary:
            raise AuthRequired("Turn 因需要登录而失败：%s" % clip(summary))
    return event


def wait_run(step: Ops, session: dict, run_id: str, timeout: float) -> dict:
    frame = step.rpc("waitForRun", {"session": session, "run_id": run_id}, timeout=timeout)
    return handle_terminal(step.ctx, run_id, frame)


def send_message(step: Step, session: dict, message: dict, marker: str, timeout: float = 60.0) -> str:
    """发送一条消息（计 1 个 prompt），检查回执并返回 Run_ID。"""
    step.before_prompt()
    receipt = as_dict(step.rpc_ok("send", {"session": session, "message": message}, timeout=timeout))
    sid = text_of(session.get("native_session_id"))
    step.require(receipt.get("accepted") is True, "send 回执 accepted 为 true")
    step.check(receipt.get("visible") is True, "send 回执 visible 为 true（Kiro 已确认受理）")
    run_id = text_of(receipt.get("native_message_id"))
    step.require(bool(run_id), "send 回执带 Run_ID（native_message_id）")
    canonical = text_of(receipt.get("canonical_native_session_id"))
    if canonical:
        step.check(canonical == sid, "send 回执的 canonical_native_session_id 为该会话")
    step.ctx.track_run(run_id, sid, marker, step.name)
    return run_id


def read_history(step: Ops, session: dict, stream_id: str, limit: int, live: bool = False,
                 timeout: float = 60.0) -> list[dict]:
    """建立历史流并等到初始读取结束（live 为 false 时为 end，为 true 时为 page_end）；返回该流的事件载荷。"""
    plugin = step.plugin
    mark = plugin.event_mark()
    result = as_dict(step.rpc_ok(
        "readHistoryStream", {"session": session, "request": {"stream_id": stream_id, "limit": limit, "live": live}}
    ))
    step.check(text_of(result.get("stream_id")) == stream_id, "readHistoryStream 回显 stream_id")
    ends = ("page_end", "end", "error") if live else ("end", "error")

    def finished(frame: dict) -> bool:
        payload = history_event_of(frame, stream_id)
        return payload is not None and payload.get("type") in ends

    last = step.wait_event(finished, timeout, mark)
    events = [p for p in (history_event_of(f, stream_id) for f in plugin.events_since(mark)) if p is not None]
    if last is None:
        raise CheckFailed("历史流 %s 在 %.0f 秒内没有结束初始读取" % (stream_id, timeout))
    return events


def history_turns(events: list[dict]) -> list[dict]:
    return [as_dict(e.get("turn")) for e in events if e.get("type") == "turn" and isinstance(e.get("turn"), dict)]


def expect_released(step: Ops, sid: str, mark: int, what: str, timeout: float = 8.0) -> bool:
    """插件日志应显示 mark 之后该会话被打开过，且最近一条记录为 session/close。"""
    lease = step.plugin.lease
    what = what.strip()
    end = time.monotonic() + timeout
    kinds: list[str] = []
    while True:
        kinds = lease.kinds(sid, mark)
        if "open" in kinds and kinds[-1] == "close":
            return step.check(True, "插件日志显示 %s 后关闭了会话（打开 %d 次、关闭 %d 次）"
                              % (what, kinds.count("open"), kinds.count("close")))
        if time.monotonic() >= end or step.deadline - time.monotonic() <= 0:
            break
        time.sleep(0.1)
    return step.check(False, "插件日志没有显示 %s 期间打开并随后关闭会话（打开 %d 次、关闭 %d 次；见“插件日志约定”）"
                      % (what, kinds.count("open"), kinds.count("close")))


def expect_not_loaded(step: Ops, sid: str, mark: int, what: str) -> bool:
    """mark 之后插件日志中不应有该会话的 session/new 或 session/load。"""
    time.sleep(0.3)
    opens = step.plugin.lease.kinds(sid, mark).count("open")
    return step.check(opens == 0, "%s 不加载会话（插件日志中打开 %d 次）" % (what.strip(), opens))


def read_detail(step: Step, what: str = "readDetail") -> dict:
    """读取测试会话的详情，并确认 3 秒内返回、不加载会话。"""
    ctx = step.ctx
    mark = step.plugin.lease.mark()
    start = time.monotonic()
    detail = as_dict(step.rpc_ok("readDetail", {"session": ctx.session}, timeout=10))
    elapsed = time.monotonic() - start
    step.check(elapsed <= 3.0, "%s 在 3 秒内返回（%.2f 秒）" % (what, elapsed))
    expect_not_loaded(step, ctx.sid, mark, what)
    return detail


def find_hint(step: Ops, sid: str, accept: Callable[[dict], bool], timeout: float) -> Optional[dict]:
    """轮询 listSessions，直到该会话的条目满足 accept；超时返回 None。"""
    end = time.monotonic() + timeout
    while True:
        hints = as_list(step.rpc_ok("listSessions", {}))
        for hint in hints:
            if isinstance(hint, dict) and text_of(hint.get("native_session_id")) == sid and accept(hint):
                return hint
        if time.monotonic() >= end:
            return None
        step.sleep(1.0)


def session_event_since(step: Ops, since: int, sid: str, accept: Callable[[dict], bool], timeout: float) -> Optional[dict]:
    """等待订阅中属于该会话、满足 accept 的事件，返回事件本身。"""
    ctx = step.ctx

    def match(frame: dict) -> bool:
        item = plugin_event_of(frame)
        return item is not None and item[0] == ctx.sub_id and ev_session_id(item[1]) == sid and accept(item[1])

    frame = step.wait_event(match, timeout, since)
    return plugin_event_of(frame)[1] if frame is not None else None


def switch_and_verify(step: Step, action: str, option: dict, field: str) -> bool:
    """执行一次切换动作并核对：ok、details_confirmed、详情的当前值、readDetail、会话随后关闭与刷新详情的 session.info。

    切换之后的刷新只更新 Hub 缓存的详情，类型为 session.info（设计决定 D13：Hub 0.1.24 不把 session.info 作为对话事件
    转给 Panel，session.updated 的 summary 会显示为一条消息）。
    """
    ctx = step.ctx
    plugin = step.plugin
    target = opt_target(option)
    want = target["option_id"]
    lease_mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    result = as_dict(step.rpc_ok("controlSession", {"session": ctx.session, "action": action, "target": target}))
    ok = step.check(result.get("ok") is True, "%s（目标 %s）返回 ok" % (action, want))
    step.check(result.get("details_confirmed") is True, "%s 返回 details_confirmed 为 true" % action)
    details = as_dict(result.get("details"))
    ok = step.check(opt_key(details.get(field)) == want, "%s 返回的详情中 %s 为 %s" % (action, field, want)) and ok
    expect_released(step, ctx.sid, lease_mark, action)
    detail = read_detail(step)
    ok = step.check(opt_key(detail.get(field)) == want, "readDetail 的 %s 随之变为 %s" % (field, want)) and ok

    def refreshed(event: dict) -> bool:
        snapshot = as_dict(ev_payload(event).get("detail_snapshot"))
        return event.get("type") == "session.info" and opt_key(snapshot.get(field)) == want

    if ctx.subscribed and session_event_since(step, ev_mark, ctx.sid, refreshed, 5.0) is None:
        step.warn("%s 后订阅没有收到 detail_snapshot.%s 为新值的 session.info" % (action, field))
    return ok


def settle_runs(ops: Ops, sid: str, wait: float = 30.0) -> bool:
    """让该会话不再有进行中的 Turn：先从订阅事件补记终态，仍未结束的发送 interrupt 并等待终态。"""
    ctx = ops.ctx
    ctx.scan_terminals()
    unfinished = ctx.unfinished_runs(sid)
    if not unfinished or ctx.plugin is None or not ctx.plugin.alive():
        return not unfinished
    session = ctx.session_obj(sid)
    say("  %s 仍有进行中的 Turn，发送 interrupt 后等待其结束" % ctx.aliases.get(sid, "会话"))
    try:
        ops.rpc("interrupt", {"session": session, "task_id": unfinished[-1]}, timeout=10)
    except SmokeError as exc:
        say("  interrupt 未成功：%s" % exc)
    for run_id in unfinished:
        try:
            handle_terminal(ctx, run_id, ops.rpc("waitForRun", {"session": session, "run_id": run_id}, timeout=wait))
        except (QuotaExhausted, AuthRequired):
            pass
        except SmokeError as exc:
            say("  等待 Turn 结束失败：%s" % exc)
    ctx.scan_terminals()
    return not ctx.unfinished_runs(sid)


# ---------------------------------------------------------------------------
# 场景
# ---------------------------------------------------------------------------


@scenario("probe", "探测与发现：probe 就绪、discover 已验证、未实现的方法返回 ok=false", deps=(), timeout=120)
def sc_probe(step: Step) -> None:
    ctx = step.ctx
    cap = wait_probe_ready(step, timeout=90 * ctx.scale)
    diag = as_dict(cap.get("diagnostics"))
    step.check(cap.get("plugin_id") == PLUGIN_ID, "probe 的 plugin_id 为 kiro")
    step.check(cap.get("integration_mode") == "protocol-native", "integration_mode 为 protocol-native")
    step.check(diag.get("component") == "Kiro CLI", "诊断的 component 为 Kiro CLI")
    ctx.kiro_version = text_of(diag.get("actual_version"))
    step.check(bool(ctx.kiro_version), "诊断的 actual_version 给出 Kiro CLI 版本（%s）" % (ctx.kiro_version or "空"))
    expected = read_manifest_capabilities()
    if not expected:
        step.warn("没有读到 pluginbridge-plugin.yaml 的 capabilities，改用设计中的取值核对")
        expected = dict(DESIGN_CAPABILITIES)
    wrong = sorted(key for key, value in expected.items() if cap.get(key) is not value)
    step.check(not wrong, "probe 的能力标志与 Manifest 一致（%d 项）%s"
               % (len(expected), "" if not wrong else "，不一致：%s" % "、".join(wrong)))
    facts = as_dict(diag.get("facts"))
    if facts.get("transport_reachable") is not True:
        step.warn("ready 诊断的 facts.transport_reachable 不是 true")
    found = as_dict(step.rpc_ok("discover", {}))
    step.check(found.get("plugin_id") == PLUGIN_ID, "discover 的 plugin_id 为 kiro")
    step.check(found.get("verified") is True, "discover 在收到 Initialize_Result 后 verified 为 true")
    step.check(bool(text_of(found.get("detail"))), "discover 带说明（detail）")
    frame = step.rpc("readStatus", {"session": {"plugin_id": PLUGIN_ID}, "run_id": ""})
    step.check(not frame.get("ok"), "未实现的 readStatus 返回 ok 为 false")
    frame = step.rpc("prismSmokeUnknownMethod", {})
    step.check(not frame.get("ok"), "未知方法返回 ok 为 false")
    step.info("Kiro CLI 版本：%s" % (ctx.kiro_version or "未知"))


@scenario("list", "会话列表：listSessions 返回本机会话，字段映射完整，且不加载会话", timeout=60)
def sc_list(step: Step) -> None:
    ctx = step.ctx
    mark = step.plugin.lease.mark()
    hints = step.rpc_ok("listSessions", {})
    step.require(isinstance(hints, list), "listSessions 返回数组")
    entries = [h for h in hints if isinstance(h, dict)]
    step.check(len(entries) == len(hints), "每个条目都是对象")
    step.check(all(h.get("plugin_id") == PLUGIN_ID for h in entries), "全部条目的 plugin_id 为 kiro")
    step.check(all(text_of(h.get("native_session_id")) for h in entries), "全部条目都有 native_session_id")
    step.check(
        all(text_of(h.get("native_thread_id")) == text_of(h.get("native_session_id")) for h in entries),
        "native_thread_id 与 native_session_id 相同",
    )
    sources = {hint_meta(h, "source") for h in entries}
    step.check(sources <= {"local", ""}, "只列出 source 为 local 的会话")
    step.check(all(hint_meta(h, "source") for h in entries), "全部条目的 metadata 带 source")
    without_mode = sum(1 for h in entries if not hint_meta(h, "agentMode"))
    if without_mode:
        step.warn("%d 个条目的 metadata 没有 agent_mode（Kiro 可能没有为这些会话记录模式）" % without_mode)
    time.sleep(0.3)
    opens = step.plugin.lease.opens_any(mark)
    step.check(opens == 0, "listSessions 不加载会话（插件日志中打开 %d 次）" % opens)
    if ctx.baseline_ids is None:
        ctx.baseline_ids = {text_of(h.get("native_session_id")) for h in entries}
    step.info("本机共有 %d 个会话（只统计数量，不显示内容）" % len(entries))


@scenario("draft", "经草稿新建会话：openDraft、controlDraft、startDraftWithMessage，首个 Turn 结束后关闭会话",
          prompts=1, timeout=300)
def sc_draft(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    project = ctx.project_dir

    # 1. 插件尚无任何会话目录时，草稿控件省略全部选项；不在目录中的目标返回 control_target_stale。
    d1 = "smoke-draft-%s-1" % ctx.tag
    opened = as_dict(step.rpc_ok("openDraft", {
        "draft_id": d1, "plugin_id": PLUGIN_ID, "cwd": project, "source_device": SOURCE_DEVICE,
        "metadata": {"request_id": d1},
    }))
    step.check(opened.get("draft_id") == d1, "openDraft 回显 draft_id")
    step.check(same_path(opened.get("cwd"), project), "openDraft 的 cwd 为一次性项目目录")
    controls = as_dict(opened.get("controls"))
    if not ctx.catalog_seen:
        has_options = any(nonempty(controls.get(k)) for k in ("model_options", "reasoning_options", "permission_options"))
        step.check(not has_options and not controls.get("plan_mode"), "插件尚无 Option_Catalog 时草稿控件省略全部选项")
    frame = step.rpc("controlDraft", {
        "draft_id": d1, "plugin_id": PLUGIN_ID, "action": "model.switch", "target": {"option_id": STALE_MODEL},
        "metadata": {"request_id": d1 + "-stale"},
    })
    step.check(is_stale(frame), "controlDraft 的目标不在 Option_Catalog 中时返回以 control_target_stale: 开头的错误")

    if ctx.baseline_ids is None:
        ctx.baseline_ids = {text_of(as_dict(h).get("native_session_id")) for h in as_list(step.rpc_ok("listSessions", {}))}

    # 2. 以首条消息开始草稿，得到测试会话。
    marker = ctx.marker("DRAFT")
    message = ctx.message("smoke-%s-draft" % ctx.tag, "Reply with exactly %s and nothing else. Do not use any tools." % marker)
    lease_mark = plugin.lease.mark()
    step.before_prompt()
    started = as_dict(step.rpc_ok("startDraftWithMessage", {
        "draft_id": d1, "plugin_id": PLUGIN_ID, "cwd": project, "message": message,
        "source_device": SOURCE_DEVICE, "metadata": {"request_id": message["prism_message_id"]},
    }, timeout=60))
    session = as_dict(started.get("session"))
    sid = text_of(session.get("native_session_id"))
    step.require(bool(sid), "startDraftWithMessage 返回新会话的 native_session_id")
    alias = ctx.register_session(sid)
    ctx.session, ctx.sid = session, sid
    ctx.catalog_seen = True
    step.info("测试会话已创建，下文称为 %s" % alias)
    receipt = as_dict(started.get("receipt"))
    visibility = as_dict(started.get("visibility"))
    step.check(session.get("plugin_id") == PLUGIN_ID, "新会话的 plugin_id 为 kiro")
    step.check(same_path(session.get("cwd"), project), "新会话的 cwd 为草稿的工作目录")
    step.check(receipt.get("accepted") is True and receipt.get("visible") is True, "首条消息的回执 accepted 与 visible 都为 true")
    step.check(visibility.get("visible") is True, "首条消息的 VisibilityResult.visible 为 true")
    run_id = text_of(receipt.get("native_message_id"))
    step.require(bool(run_id), "首条消息的回执带 Run_ID（native_message_id）")
    ctx.track_run(run_id, sid, marker, step.name)
    canonical = text_of(receipt.get("canonical_native_session_id"))
    if canonical:
        step.check(canonical == sid, "回执的 canonical_native_session_id 为新会话")

    # 3. 订阅测试会话（整个运行期间保持），等待首个 Turn 结束。
    sub = as_dict(step.rpc_ok("subscribe", {"subscription_id": ctx.sub_id, "session": session}))
    step.check(sub.get("subscribed") is True and sub.get("subscription_id") == ctx.sub_id, "subscribe 成功并回显订阅 ID")
    ctx.subscribed = sub.get("subscribed") is True
    terminal = wait_run(step, session, run_id, timeout=240)
    step.require(terminal.get("type") == "run.completed", "首个 Turn 以 run.completed 结束（实际 %s）" % terminal.get("type"))
    step.check(marker in text_of(terminal.get("summary")), "run.completed 的 summary 含本次标记")
    check_terminal_event(step, terminal, run_id, sid)
    expect_released(step, sid, lease_mark, "新建会话的首个 Turn 结束")

    # 4. 新会话出现在列表中；attachSession 与 conversation.select 不加载会话。
    hint = find_hint(step, sid, lambda h: True, timeout=15)
    step.check(hint is not None, "listSessions 包含新会话")
    if hint is not None:
        step.check(same_path(hint.get("cwd"), project), "列表中新会话的 cwd 为一次性项目目录")
        step.check(hint_meta(hint, "source") in ("local", ""), "列表中新会话的 source 为 local")
    mark = plugin.lease.mark()
    attached = as_dict(step.rpc_ok("attachSession", {
        "prism_conversation_id": "smoke-conv-%s" % ctx.tag, "plugin_id": PLUGIN_ID, "native_session_id": sid,
        "native_thread_id": sid, "cwd": project, "source_device": SOURCE_DEVICE, "metadata": {},
    }))
    step.check(attached.get("native_session_id") == sid, "attachSession 返回同一会话")
    step.check(same_path(attached.get("cwd"), project), "attachSession 返回会话的工作目录")
    selected = as_dict(step.rpc_ok("controlSession", {"session": session, "action": "conversation.select"}))
    step.check(selected.get("ok") is True and selected.get("thread_id") == sid, "conversation.select 返回 ok 与会话 ID")
    step.check(as_dict(selected.get("details")).get("selected") is True, "conversation.select 的 details.selected 为 true")
    expect_not_loaded(step, sid, mark, "attachSession 与 conversation.select ")

    # 5. 有了会话目录后再开一个草稿：控件提供选项，controlDraft 记录选择；草稿不启动、不加载任何会话。
    d2 = "smoke-draft-%s-2" % ctx.tag
    mark = plugin.lease.mark()
    opened2 = as_dict(step.rpc_ok("openDraft", {
        "draft_id": d2, "plugin_id": PLUGIN_ID, "cwd": project, "source_device": SOURCE_DEVICE,
        "metadata": {"request_id": d2},
    }))
    c2 = as_dict(opened2.get("controls"))
    models = as_list(c2.get("model_options"))
    perms = {opt_key(o): o for o in as_list(c2.get("permission_options"))}
    plan = plan_action(c2)
    step.check(bool(models), "已有会话目录后，草稿控件提供模型选项")
    step.check({"on", "off"} <= set(perms), "草稿控件提供权限选项 on 与 off")
    step.check(plan is not None, "草稿控件提供 plan_mode 与 plan.set")
    step.check(not c2.get("current_model") and not c2.get("current_permission"), "用户未选择时草稿不显示模型与权限的当前值")
    step.check(as_dict(c2.get("plan_mode")).get("enabled") is not True, "用户未选择时草稿的 plan_mode.enabled 为 false")
    if models:
        target = opt_target(models[0])
        result = as_dict(step.rpc_ok("controlDraft", {
            "draft_id": d2, "plugin_id": PLUGIN_ID, "action": "model.switch", "target": target, "metadata": {},
        }))
        step.check(opt_key(as_dict(result.get("controls")).get("current_model")) == target["option_id"],
                   "controlDraft model.switch 后草稿的 current_model 为所选模型")
    if "off" in perms:
        target = opt_target(perms["off"])
        result = as_dict(step.rpc_ok("controlDraft", {
            "draft_id": d2, "plugin_id": PLUGIN_ID, "action": "permission.switch", "target": target, "metadata": {},
        }))
        step.check(opt_key(as_dict(result.get("controls")).get("current_permission")) == "off",
                   "controlDraft permission.switch 后草稿的 current_permission 为 off")
    if plan is not None:
        result = as_dict(step.rpc_ok("controlDraft", {
            "draft_id": d2, "plugin_id": PLUGIN_ID, "action": "plan.set", "target": plan, "metadata": {},
        }))
        step.check(as_dict(as_dict(result.get("controls")).get("plan_mode")).get("enabled") is plan["enabled"],
                   "controlDraft plan.set 后草稿的 plan_mode.enabled 为 %s" % str(plan["enabled"]).lower())
    time.sleep(0.3)
    opens = plugin.lease.opens_any(mark)
    step.check(opens == 0, "openDraft 与 controlDraft 不加载任何会话（插件日志中打开 %d 次）" % opens)


@scenario("send", "发送消息与流式进度：send 回执、订阅进度、live 历史流，等待 Turn 期间其他请求不被阻塞",
          prompts=1, deps=("draft",), timeout=300)
def sc_send(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    session, sid = ctx.session, ctx.sid

    # live 历史流：初始读取以 page_end 结束，读完立即关闭会话；之后插件发起的 Turn 以 source=live 推送。
    live_id = "smoke-live-%s" % ctx.tag
    mark = plugin.lease.mark()
    initial = read_history(step, session, live_id, limit=1, live=True)
    step.check(bool(initial) and initial[-1].get("type") == "page_end", "live 历史流的初始读取以 page_end 结束")
    expect_released(step, sid, mark, "live 历史流的初始读取")

    marker = ctx.marker("SEND")
    text = ("First output exactly %s on its own line, then list the integers from 1 to 30, one per line. "
            "Do not use any tools." % marker)
    message = ctx.message("smoke-%s-send" % ctx.tag, text)
    lease_mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    run_id = send_message(step, session, message, marker)

    # waitForRun 阻塞期间 readDetail 照常返回（PluginBridge 请求并发分发）。
    waiting = plugin.request("adapter.waitForRun", {"session": session, "run_id": run_id})
    start = time.monotonic()
    detail = as_dict(step.rpc_ok("readDetail", {"session": session}, timeout=10))
    elapsed = time.monotonic() - start
    step.check(elapsed <= 3.0, "waitForRun 等待期间 readDetail 在 3 秒内返回（%.2f 秒）" % elapsed)
    if not waiting.done():
        run = as_dict(detail.get("run"))
        step.check(detail.get("status") == "running" or run.get("active") is True,
                   "Turn 进行中时详情的运行状态为 running")
    else:
        step.warn("Turn 结束得太快，未能验证 waitForRun 期间的并发与运行状态")
    terminal = handle_terminal(ctx, run_id, waiting.wait(step.budget(240)))
    step.require(terminal.get("type") == "run.completed", "Turn 以 run.completed 结束（实际 %s）" % terminal.get("type"))
    step.check(marker in text_of(terminal.get("summary")), "run.completed 的 summary 含本次标记")
    check_terminal_event(step, terminal, run_id, sid)

    # 订阅：Turn 结束前收到 running 进度，终态事件与 waitForRun 的返回值相同。
    time.sleep(0.5)
    mine = [item[1] for item in (plugin_event_of(f) for f in plugin.events_since(ev_mark))
            if item is not None and item[0] == ctx.sub_id and ev_session_id(item[1]) == sid]
    terminals = [e for e in mine if e.get("type") in TERMINAL_TYPES and ev_run_id(e) == run_id]
    end_at = mine.index(terminals[0]) if terminals else len(mine)
    progress = [e for e in mine[:end_at] if e.get("status") == "running" and ev_run_id(e) in ("", run_id)]
    step.check(bool(progress), "订阅在 Turn 结束前收到 status 为 running 的进度事件（%d 个）" % len(progress))
    step.check(any(text_of(e.get("summary")) for e in progress), "进度事件带回复摘要（summary）")
    if progress and not any(marker in text_of(e.get("summary")) for e in progress):
        step.warn("进度事件的 summary 中没有出现标记")
    step.check(len(terminals) == 1, "订阅收到该 Turn 的终态事件恰好 1 个（实际 %d 个）" % len(terminals))
    if terminals:
        same = terminals[0].get("type") == terminal.get("type") and terminals[0].get("summary") == terminal.get("summary")
        step.check(same, "订阅的终态事件与 waitForRun 的返回值一致")

    # live 历史流：带标记的回复以 source=live 推送，同一 Turn 的 revision 严格递增，先 append 后 replace。
    live = [p for p in (history_event_of(f, live_id) for f in plugin.events_since(ev_mark))
            if p is not None and p.get("type") == "turn" and p.get("source") == "live"]
    step.check(bool(live), "live 历史流推送了 source 为 live 的 turn 事件（%d 个）" % len(live))
    step.check(any(marker in turn_text(e.get("turn"), "assistant") for e in live), "live turn 事件的助手消息含本次标记")
    replayed = [p for p in (history_event_of(f, live_id) for f in plugin.events_since(ev_mark))
                if p is not None and p.get("type") == "turn" and p.get("source") == "initial"]
    step.check(not replayed, "send 重新加载会话时，live 历史流没有重复推送回放（%d 个 initial 事件）" % len(replayed))
    strangers = [e for e in (item[1] for item in (plugin_event_of(f) for f in plugin.events_since(ev_mark))
                             if item is not None and item[0] == ctx.sub_id) if ev_session_id(e) not in ("", sid)]
    step.check(not strangers, "订阅只收到测试会话自己的事件（其他会话的事件 %d 个）" % len(strangers))
    by_turn: dict[str, list[dict]] = {}
    for e in live:
        by_turn.setdefault(text_of(as_dict(e.get("turn")).get("turn_id")), []).append(e)
    monotonic_ok = all(
        all(int(as_dict(a.get("turn")).get("revision") or 0) < int(as_dict(b.get("turn")).get("revision") or 0)
            for a, b in zip(items, items[1:]))
        for items in by_turn.values()
    )
    step.check(monotonic_ok, "同一 Turn 的 live revision 严格递增")
    ops_ok = all(items[0].get("operation") == "append" and all(e.get("operation") == "replace" for e in items[1:])
                 for items in by_turn.values())
    step.check(ops_ok, "新 Turn 先以 append 推送，之后以 replace 更新")
    step.rpc_ok("cancelHistoryStream", {"stream_id": live_id})
    expect_released(step, sid, lease_mark, "Turn 结束")


@scenario("wait", "waitForRun：已结束的 Turn 立即返回记录的终态，空 Run_ID 取最近一次 Turn，未知 Run_ID 返回错误",
          deps=("send",), timeout=60)
def sc_wait(step: Step) -> None:
    ctx = step.ctx
    session = ctx.session
    run_id = ctx.last_run_id(ctx.sid)
    step.require(bool(run_id), "已有一个由本次运行发起的 Turn")
    before = as_dict(ctx.runs[run_id]["terminal"])
    start = time.monotonic()
    again = wait_run(step, session, run_id, timeout=20)
    elapsed = time.monotonic() - start
    step.check(elapsed <= 5.0, "已结束的 Turn 立即返回终态（%.2f 秒）" % elapsed)
    step.check(again.get("type") == before.get("type") and ev_run_id(again) == run_id, "再次等待返回与之前相同的终态")
    latest = wait_run(step, session, "", timeout=20)
    step.check(ev_run_id(latest) == run_id and latest.get("type") == before.get("type"),
               "空 Run_ID 返回该会话最近一次由插件发起的 Turn")
    frame = step.rpc("waitForRun", {"session": session, "run_id": "smoke-unknown-run-%s" % ctx.tag}, timeout=20)
    step.check(not frame.get("ok"), "未知 Run_ID 返回 ok 为 false 的错误")


@scenario("history", "历史流：从新到旧推送 Turn，TurnID 稳定，limit 生效，verifyVisibility 按标记判断，读完关闭会话",
          deps=("draft",), timeout=180)
def sc_history(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    session, sid = ctx.session, ctx.sid
    markers = ctx.completed_markers(sid)
    step.require(bool(markers), "已有以 run.completed 结束、带标记的 Turn")

    mark = plugin.lease.mark()
    events = read_history(step, session, "smoke-history-%s-1" % ctx.tag, limit=20)
    step.check(events[-1].get("type") == "end", "历史流以 end 结束（不是 error）")
    turns = history_turns(events)
    step.require(bool(turns), "历史流至少推送一个 Turn")
    turn_events = [e for e in events if e.get("type") == "turn"]
    step.check(all(e.get("source") == "initial" and e.get("operation") == "append" for e in turn_events),
               "初始读取的 turn 事件 source 为 initial、operation 为 append")
    step.check(all(int(as_dict(e.get("turn")).get("revision") or 0) == 1 for e in turn_events), "初始读取的 revision 都为 1")
    step.check(len(turns) <= 20, "Turn 数不超过 20（实际 %d）" % len(turns))
    step.check(all(turn_text(t, "user") and turn_text(t, "assistant") for t in turns),
               "每个 Turn 都有用户消息与助手消息")
    positions = []
    for marker in markers:
        found = [i for i, t in enumerate(turns) if marker in turn_text(t, "user")]
        positions.append(found[0] if found else -1)
    step.check(all(p >= 0 for p in positions), "历史流包含本次运行每个带标记的 Turn（%d 个）" % len(markers))
    step.check(positions == sorted(positions, reverse=True), "Turn 按从新到旧的顺序推送")
    step.check(markers[-1] in turn_text(turns[0], "assistant"), "最新 Turn 的助手消息含该 Turn 的标记")
    expect_released(step, sid, mark, "读取历史流")

    mark = plugin.lease.mark()
    second = history_turns(read_history(step, session, "smoke-history-%s-2" % ctx.tag, limit=20))
    ids_first = [(text_of(t.get("turn_id")), text_of(t.get("order_key"))) for t in turns]
    ids_second = [(text_of(t.get("turn_id")), text_of(t.get("order_key"))) for t in second]
    step.check(all(a and b for a, b in ids_first), "每个 Turn 都有 turn_id 与 order_key")
    step.check(ids_first == ids_second, "两次读取的 turn_id 与 order_key 一致")
    expect_released(step, sid, mark, "第二次读取历史流")

    mark = plugin.lease.mark()
    one = history_turns(read_history(step, session, "smoke-history-%s-3" % ctx.tag, limit=1))
    step.check(len(one) == 1 and text_of(one[0].get("turn_id")) == ids_first[0][0], "limit 为 1 时只推送最新的一个 Turn")
    expect_released(step, sid, mark, "limit 为 1 的历史读取")

    mark = plugin.lease.mark()
    seen = as_dict(step.rpc_ok("verifyVisibility", {"session": session, "marker": markers[-1]}, timeout=40))
    step.check(seen.get("visible") is True, "verifyVisibility 对已发送的标记返回 visible 为 true")
    expect_released(step, sid, mark, "verifyVisibility")
    mark = plugin.lease.mark()
    unseen = as_dict(step.rpc_ok("verifyVisibility", {"session": session, "marker": ctx.marker("NEVER_SENT")}, timeout=40))
    step.check(unseen.get("visible") is False, "verifyVisibility 对从未发送的标记返回 visible 为 false")
    expect_released(step, sid, mark, "第二次 verifyVisibility")


@scenario("model", "模型切换：model.switch 切到另一个模型再切回，详情随之变化，过期目标返回 control_target_stale",
          deps=("draft",), timeout=150)
def sc_model(step: Step) -> None:
    ctx = step.ctx
    detail = read_detail(step)
    options = [o for o in as_list(detail.get("model_options")) if opt_key(o)]
    step.require(bool(options), "详情提供 model_options（Kiro 公布了 model 配置项）")
    step.require("model.switch" in action_ids(detail), "详情的 actions 含 model.switch")
    current = opt_key(detail.get("current_model"))
    step.require(bool(current), "详情提供 current_model")
    by_key = {opt_key(o): o for o in options}
    step.check(current in by_key, "current_model 在 model_options 中")
    if ctx.args.model:
        step.require(ctx.args.model in by_key, "--model 指定的模型在 model_options 中（可选：%s）" % "、".join(by_key))
        target = by_key[ctx.args.model]
    else:
        others = [o for o in options if opt_key(o) != current]
        step.require(bool(others), "model_options 中有当前模型以外的选项")
        target = others[0]
    switch_and_verify(step, "model.switch", target, "current_model")
    if current in by_key and opt_key(target) != current:
        switch_and_verify(step, "model.switch", by_key[current], "current_model")
    mark = step.plugin.lease.mark()
    frame = step.rpc("controlSession", {"session": ctx.session, "action": "model.switch",
                                        "target": {"option_id": STALE_MODEL}})
    step.check(is_stale(frame), "不在 model_options 中的目标返回以 control_target_stale: 开头的错误")
    expect_not_loaded(step, ctx.sid, mark, "被拒绝的 model.switch ")


def reasoning_choices(snapshot: Any) -> list:
    return [o for o in as_list(as_dict(snapshot).get("reasoning_options")) if opt_key(o)]


def verify_reasoning_switch(step: Step, detail: dict) -> None:
    """详情公布了推理强度选项时，reasoning.switch 切到另一个取值再切回，逐次核对详情与会话关闭。"""
    options = reasoning_choices(detail)
    step.require("reasoning.switch" in action_ids(detail), "详情的 actions 含 reasoning.switch")
    current = opt_key(detail.get("current_reasoning"))
    others = [o for o in options if opt_key(o) != current]
    step.require(bool(others), "reasoning_options 中有当前取值以外的选项")
    switch_and_verify(step, "reasoning.switch", others[0], "current_reasoning")
    original = [o for o in options if opt_key(o) == current]
    if original:
        switch_and_verify(step, "reasoning.switch", original[0], "current_reasoning")


def restore_model(step: Step, option: dict) -> None:
    """场景中途失败时把测试会话切回原模型（用独立的期限），免得之后的场景用别的模型发送 prompt。"""
    ops = Ops(step.ctx, 30 * step.ctx.scale)
    try:
        frame = ops.rpc("controlSession", {"session": step.ctx.session, "action": "model.switch",
                                           "target": opt_target(option)}, timeout=20)
        ok = frame.get("ok") is True
    except SmokeError:
        ok = False
    step.check(ok, "场景中途失败后把测试会话切回模型 %s" % opt_key(option))


# reasoning 场景在当前模型没有推理强度时，最多换用几个其他模型寻找公布了 effortLevel 的模型（切换模型不发送 prompt）。
EFFORT_MODEL_TRIES = 6


@scenario("reasoning", "推理强度：在公布 effortLevel 的模型上切换再切回；没有推理强度的模型在详情与草稿中省略该控件",
          deps=("draft",), timeout=120)
def sc_reasoning(step: Step) -> None:
    ctx = step.ctx
    detail = read_detail(step)
    options = reasoning_choices(detail)
    if options:
        step.info("当前模型公布了推理强度选项（%d 个），验证 reasoning.switch" % len(options))
        verify_reasoning_switch(step, detail)
        return
    step.check(not detail.get("current_reasoning"), "详情省略 current_reasoning")
    step.check("reasoning.switch" not in action_ids(detail), "详情的 actions 不含 reasoning.switch")
    draft_id = "smoke-draft-%s-reasoning" % ctx.tag
    opened = as_dict(step.rpc_ok("openDraft", {
        "draft_id": draft_id, "plugin_id": PLUGIN_ID, "cwd": ctx.project_dir, "source_device": SOURCE_DEVICE,
        "metadata": {"request_id": draft_id},
    }))
    controls = as_dict(opened.get("controls"))
    step.check(not nonempty(controls.get("reasoning_options")) and not controls.get("current_reasoning")
               and "reasoning.switch" not in action_ids(controls), "草稿控件同样省略推理强度及其切换动作")
    mark = step.plugin.lease.mark()
    frame = step.rpc("controlSession", {"session": ctx.session, "action": "reasoning.switch",
                                        "target": {"option_id": "high"}})
    step.check(not frame.get("ok"), "未公布推理强度时 reasoning.switch 返回错误")
    expect_not_loaded(step, ctx.sid, mark, "被拒绝的 reasoning.switch ")
    original_model = opt_key(detail.get("current_model"))
    step.info("当前模型 %s 没有推理强度选项（effortLevel）" % (original_model or "（未知）"))

    # Kiro 按模型公布 effortLevel（3.7.1 实测：切到 claude-opus-5.5 后出现，切回 auto 后消失）。换到公布了推理强度的
    # 模型验证 reasoning.switch，最后切回原模型；中途失败时同样切回。
    models = [o for o in as_list(detail.get("model_options")) if opt_key(o)]
    by_key = {opt_key(o): o for o in models}
    candidates = [o for o in models if opt_key(o) != original_model][:EFFORT_MODEL_TRIES]
    if original_model not in by_key or not candidates:
        step.info("详情没有可换用的其他模型，只确认了推理强度控件被省略")
        return
    switched = restored = False
    try:
        found = None
        for option in candidates:
            switched = True  # 请求超时时 Kiro 可能已经切换，同样需要切回
            result = as_dict(step.rpc_ok("controlSession", {"session": ctx.session, "action": "model.switch",
                                                            "target": opt_target(option)}))
            step.require(result.get("ok") is True, "model.switch（目标 %s）返回 ok" % opt_key(option))
            if reasoning_choices(result.get("details")):
                found = option
                break
        if found is None:
            step.info("试过的 %d 个其他模型都没有公布推理强度选项（effortLevel）" % len(candidates))
        else:
            step.info("模型 %s 公布了推理强度选项，验证 reasoning.switch" % opt_key(found))
            verify_reasoning_switch(step, read_detail(step))
        switch_and_verify(step, "model.switch", by_key[original_model], "current_model")
        restored = True
        step.check(not reasoning_choices(read_detail(step)), "切回模型 %s 后详情再次省略推理强度" % original_model)
    finally:
        if switched and not restored:
            restore_model(step, by_key[original_model])


def check_agent_mode(step: Step, expected: str) -> None:
    """从会话列表的 metadata.agent_mode 确认 Kiro 中的实际模式。"""
    ctx = step.ctx
    hint = find_hint(step, ctx.sid, lambda h: hint_meta(h, "agentMode") == expected, timeout=10)
    if hint is not None:
        step.check(True, "会话列表中该会话的 agent_mode 为 %s" % expected)
        return
    last = find_hint(step, ctx.sid, lambda h: True, timeout=0)
    actual = hint_meta(last, "agentMode") if last else ""
    if not actual:
        step.warn("会话列表没有提供 agent_mode，无法确认实际模式为 %s" % expected)
    else:
        step.check(False, "会话列表中该会话的 agent_mode 为 %s（实际 %s）" % (expected, actual))


@scenario("mode", "模式切换：plan.set 为 true 时切到 quick-spec，为 false 时切回 vibe，详情与会话列表随之变化",
          deps=("draft",), timeout=150)
def sc_mode(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    detail = read_detail(step)
    step.require(isinstance(detail.get("plan_mode"), dict), "详情提供 plan_mode（Kiro 公布了 spec 与 quick-spec）")
    enabled = as_dict(detail.get("plan_mode")).get("enabled") is True
    step.check(not enabled, "新会话默认 vibe，plan_mode.enabled 为 false")
    for want in ([True, False] if not enabled else [False, True]):
        target = plan_action(detail)
        step.require(target is not None and target["enabled"] is want, "plan_mode 提供目标为 %s 的 plan.set" % str(want).lower())
        mark = plugin.lease.mark()
        result = as_dict(step.rpc_ok("controlSession", {"session": ctx.session, "action": "plan.set", "target": target}))
        step.check(result.get("ok") is True and result.get("details_confirmed") is True,
                   "plan.set（enabled=%s）返回 ok 与 details_confirmed" % str(want).lower())
        details = as_dict(result.get("details"))
        step.check(as_dict(details.get("plan_mode")).get("enabled") is want,
                   "plan.set 后详情的 plan_mode.enabled 为 %s" % str(want).lower())
        follow = plan_action(details)
        step.check(follow is not None and follow["enabled"] is (not want), "plan.set 后新的 plan.set 目标取相反值")
        expect_released(step, ctx.sid, mark, "plan.set")
        check_agent_mode(step, "quick-spec" if want else "vibe")
        detail = read_detail(step)
        step.check(as_dict(detail.get("plan_mode")).get("enabled") is want,
                   "readDetail 的 plan_mode.enabled 随之变为 %s" % str(want).lower())


@scenario("permission", "权限切换：permission.switch 把测试会话设为 Supervised（autopilot 为 off），current_permission 随之变化",
          deps=("draft",), timeout=90)
def sc_permission(step: Step) -> None:
    detail = read_detail(step)
    options = {opt_key(o): o for o in as_list(detail.get("permission_options"))}
    step.require({"on", "off"} <= set(options), "详情的 permission_options 含 on 与 off")
    labels = {"on": "自动执行（Autopilot）", "off": "修改前请求审批（Supervised）"}
    for key, label in labels.items():
        if text_of(options[key].get("label")) != label:
            step.warn("权限选项 %s 的标签不是“%s”" % (key, label))
    step.require("permission.switch" in action_ids(detail), "详情的 actions 含 permission.switch")
    current = opt_key(detail.get("current_permission"))
    step.check(current == "on", "新会话默认 Autopilot（current_permission 为 on）")
    if current == "off":
        switch_and_verify(step, "permission.switch", options["on"], "current_permission")
    switch_and_verify(step, "permission.switch", options["off"], "current_permission")
    after = read_detail(step)
    step.require(opt_key(after.get("current_permission")) == "off", "测试会话保持 Supervised，供工具审批场景使用")


@scenario("rename", "重命名：空名称被拒，rename 后推送带新标题的 session.info，会话列表显示新标题，且不加载会话",
          deps=("draft",), timeout=60)
def sc_rename(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    frame = step.rpc("controlSession", {"session": ctx.session, "action": "rename", "name": "   "})
    step.check(not frame.get("ok"), "只含空白的名称返回错误")
    title = "Prism 冒烟 %s 已重命名" % ctx.tag
    result = as_dict(step.rpc_ok("controlSession", {"session": ctx.session, "action": "rename", "name": title}))
    step.check(result.get("ok") is True, "rename 返回 ok")
    if ctx.subscribed:
        # 重命名只刷新 Hub 的会话目录与缓存详情，类型为 session.info（设计决定 D13）。
        event = session_event_since(
            step, ev_mark, ctx.sid,
            lambda e: e.get("type") == "session.info" and as_dict(ev_payload(e).get("session_hint")).get("title") == title,
            10.0,
        )
        step.check(event is not None, "订阅收到 session_hint 带新标题的 session.info")
    hint = find_hint(step, ctx.sid, lambda h: h.get("title") == title, timeout=15)
    step.check(hint is not None, "listSessions 显示新标题")
    expect_not_loaded(step, ctx.sid, mark, "rename ")


def choose_allow_once(actions: list) -> Optional[dict]:
    """从审批动作中选出“一次性允许”：Kiro 的 optionId 为 accept（名称 Allow），不选 always 与 reject 类选项。"""
    items = [a for a in actions if isinstance(a, dict) and text_of(a.get("id"))]
    for action in items:
        if text_of(action.get("id")).lower() in ("accept", "allow", "allow_once", "allow-once"):
            return action
    for action in items:
        if text_of(action.get("label")).strip().lower() in ("allow", "allow once", "允许"):
            return action
    for action in items:
        words = (text_of(action.get("id")) + " " + text_of(action.get("label"))).lower()
        if not any(w in words for w in ("always", "reject", "deny", "拒绝", "始终", "总是")):
            return action
    return None


@scenario("approval", "工具审批：Supervised 会话中让 agent 执行一条无害命令，收到 approval.required 后一次性允许，Turn 正常结束",
          prompts=1, deps=("permission",), timeout=420)
def sc_approval(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    session, sid = ctx.session, ctx.sid
    detail = read_detail(step)
    step.require(opt_key(detail.get("current_permission")) == "off", "测试会话为 Supervised（autopilot 为 off）")
    step.require(ctx.subscribed, "测试会话已订阅（审批请求经订阅推送）")
    marker = ctx.marker("APPROVAL")
    text = ("Use your shell tool to run exactly this command in the current working directory: "
            "echo prism-smoke > prism_smoke_approval.txt . After it finishes, reply with exactly %s. "
            "Do not run any other command." % marker)
    message = ctx.message("smoke-%s-approval" % ctx.tag, text)
    lease_mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    run_id = send_message(step, session, message, marker)

    resolved_ids: list[str] = []
    while True:
        def next_event(e: dict) -> bool:
            if e.get("type") in TERMINAL_TYPES:
                return ev_run_id(e) == run_id
            return e.get("type") == "approval.required" and text_of(ev_payload(e).get("approval_request_id")) not in resolved_ids

        event = session_event_since(step, ev_mark, sid, next_event, 240.0)
        if event is None:
            raise CheckFailed("没有等到审批请求或 Turn 结束")
        if event.get("type") in TERMINAL_TYPES:
            break
        payload = ev_payload(event)
        approval_id = text_of(payload.get("approval_request_id"))
        actions = as_list(payload.get("actions"))
        if not resolved_ids:
            step.check(event.get("status") == "waiting_approval", "approval.required 事件的 status 为 waiting_approval")
            step.check(bool(approval_id), "approval.required 带 approval_request_id")
            step.check(bool(actions) and all(text_of(as_dict(a).get("id")) and text_of(as_dict(a).get("label")) for a in actions),
                       "审批动作都带 id 与 label（%d 个）" % len(actions))
            step.check(isinstance(payload.get("detail_snapshot"), dict), "approval.required 带 detail_snapshot")
            during = read_detail(step, "审批待处理时的 readDetail")
            step.check(during.get("status") == "waiting_approval", "审批待处理时详情的 status 为 waiting_approval")
            step.check(text_of(as_dict(during.get("approval")).get("approval_request_id")) == approval_id,
                       "审批待处理时详情的 approval 为该审批")
        action = choose_allow_once(actions)
        step.require(action is not None, "审批动作中有一次性允许的选项")
        resolve_mark = plugin.event_mark()
        step.rpc_ok("resolveApproval", {
            "prism_conversation_id": "", "plugin_id": PLUGIN_ID, "session": session,
            "approval_request_id": approval_id, "action_id": text_of(action.get("id")),
            "source_device": SOURCE_DEVICE, "metadata": {"request_id": "smoke-%s-resolve-%d" % (ctx.tag, len(resolved_ids))},
        })
        resolved_ids.append(approval_id)
        done = session_event_since(
            step, resolve_mark, sid,
            lambda e: e.get("type") == "approval.resolve" and text_of(ev_payload(e).get("approval_request_id")) == approval_id,
            15.0,
        )
        step.check(done is not None, "resolveApproval 后收到对应的 approval.resolve")
        if len(resolved_ids) >= 5:
            step.warn("agent 已请求 5 次审批，不再继续批准，改为中断")
            step.rpc("interrupt", {"session": session, "task_id": run_id}, timeout=10)
            break
    step.check(bool(resolved_ids), "Supervised 会话中执行命令前出现了审批请求")
    terminal = wait_run(step, session, run_id, timeout=240)
    step.check(terminal.get("type") == "run.completed", "批准后 Turn 以 run.completed 结束（实际 %s）" % terminal.get("type"))
    if marker not in text_of(terminal.get("summary")):
        step.warn("最终回复中没有出现标记")
    if resolved_ids:
        frame = step.rpc("resolveApproval", {
            "prism_conversation_id": "", "plugin_id": PLUGIN_ID, "session": session,
            "approval_request_id": resolved_ids[0], "action_id": "accept", "source_device": SOURCE_DEVICE, "metadata": {},
        })
        step.check(is_stale(frame), "再次回复已处理的审批返回以 control_target_stale: 开头的错误")
    after = read_detail(step, "Turn 结束后的 readDetail")
    step.check(not after.get("approval") and after.get("status") != "waiting_approval", "Turn 结束后详情不再有待处理审批")
    if os.path.exists(os.path.join(ctx.project_dir, "prism_smoke_approval.txt")):
        step.info("批准的命令已在一次性项目目录中执行")
    else:
        step.warn("一次性项目目录中没有找到命令应写出的文件（agent 可能执行了不同的命令）")
    expect_released(step, sid, lease_mark, "审批 Turn 结束")


@scenario("interrupt", "中断：Turn 进行中 interrupt 在 2 秒内返回，Turn 以 run.interrupted 结束；空闲时 interrupt 不访问 Kiro",
          prompts=1, deps=("draft",), timeout=240)
def sc_interrupt(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    session, sid = ctx.session, ctx.sid
    text = "Count from 1 to 400, writing each number on its own line, with no other text. Do not use any tools."
    message = ctx.message("smoke-%s-interrupt" % ctx.tag, text)
    lease_mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    run_id = send_message(step, session, message, "")

    def started(e: dict) -> bool:
        if e.get("type") in TERMINAL_TYPES:
            return ev_run_id(e) == run_id
        return e.get("status") == "running" or e.get("type") == "approval.required"

    first = session_event_since(step, ev_mark, sid, started, 25.0) if ctx.subscribed else None
    if first is not None and first.get("type") in TERMINAL_TYPES:
        raise CheckFailed("Turn 在中断前已结束（%s），无法验证中断" % first.get("type"))
    if first is None:
        step.info("25 秒内没有收到进度事件，仍发送中断")
    start = time.monotonic()
    result = as_dict(step.rpc_ok("interrupt", {"session": session, "task_id": run_id}, timeout=10))
    elapsed = time.monotonic() - start
    step.check(result.get("ok") is True, "interrupt 返回 ok")
    step.check(elapsed <= 2.0, "interrupt 在 2 秒内返回（%.2f 秒）" % elapsed)
    terminal = wait_run(step, session, run_id, timeout=60)
    step.check(terminal.get("type") == "run.interrupted", "被中断的 Turn 以 run.interrupted 结束（实际 %s）" % terminal.get("type"))
    check_terminal_event(step, terminal, run_id, sid)
    if ctx.subscribed:
        event = session_event_since(step, ev_mark, sid,
                                    lambda e: e.get("type") in TERMINAL_TYPES and ev_run_id(e) == run_id, 5.0)
        step.check(event is not None and event.get("type") == "run.interrupted", "订阅收到 run.interrupted")
        approvals = [text_of(ev_payload(item[1]).get("approval_request_id"))
                     for item in (plugin_event_of(f) for f in plugin.events_since(ev_mark))
                     if item is not None and item[1].get("type") == "approval.required"]
        resolved = {text_of(ev_payload(item[1]).get("approval_request_id"))
                    for item in (plugin_event_of(f) for f in plugin.events_since(ev_mark))
                    if item is not None and item[1].get("type") == "approval.resolve"}
        if approvals:
            step.check(set(approvals) <= resolved, "中断时待处理的审批都推送了 approval.resolve")
    expect_released(step, sid, lease_mark, "被中断的 Turn 结束")
    mark = plugin.lease.mark()
    idle = as_dict(step.rpc_ok("interrupt", {"session": session, "task_id": ""}, timeout=10))
    step.check(idle.get("ok") is True, "空闲会话的 interrupt 直接返回 ok")
    expect_not_loaded(step, sid, mark, "空闲会话的 interrupt ")


@scenario("image", "图片附件：附带脚本生成的红色 PNG，agent 能识别颜色；事件与历史只带图片元数据，不含 base64 与本地路径",
          prompts=1, deps=("draft",), timeout=240)
def sc_image(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    session, sid = ctx.session, ctx.sid
    png = make_png(32, 32, (220, 20, 20))
    image_path = os.path.join(ctx.out_dir, "smoke-red.png")
    with open(image_path, "wb") as f:
        f.write(png)
    data = base64.b64encode(png).decode("ascii")
    text = ("What is the dominant color of the attached image? Answer with exactly one English word and nothing else. "
            "Do not use any tools.")
    attachment = {"name": "smoke-red.png", "mime_type": "image/png", "local_path": image_path}
    message = ctx.message("smoke-%s-image" % ctx.tag, text, attachments=[attachment])
    lease_mark = plugin.lease.mark()
    raw_mark = plugin.raw_mark()
    run_id = send_message(step, session, message, "")
    terminal = wait_run(step, session, run_id, timeout=180)
    step.require(terminal.get("type") == "run.completed", "图片 Turn 以 run.completed 结束（实际 %s）" % terminal.get("type"))
    summary = text_of(terminal.get("summary"))

    events = read_history(step, session, "smoke-history-%s-image" % ctx.tag, limit=1)
    turns = history_turns(events)
    # run.completed 的 summary 只含回复的开头。上一个场景刚中断了同一会话中的 Turn，被中断的请求仍在 Kiro 的会话上下文中，
    # agent 可能先补答它（实测先数完 1 到 400 再回答 Red），因此以历史中完整的助手回复判断。
    reply = turn_text(turns[0], "assistant") if turns else ""
    step.check(mentions_red(summary) or mentions_red(reply), "agent 识别出图片为红色（图片已作为内容块送达）")
    if mentions_red(reply) and not mentions_red(summary):
        step.warn("颜色只出现在历史中的完整回复里，不在 run.completed 的 summary（回复开头）中；agent 可能先补答了被中断的请求")
    step.require(len(turns) == 1, "历史流推送了图片所在的最新 Turn")
    users = [m for m in as_list(turns[0].get("messages")) if text_of(as_dict(m).get("role")).lower() == "user"]
    attachments = [a for m in users for a in as_list(as_dict(as_dict(m).get("metadata")).get("attachments")) if isinstance(a, dict)]
    images = [a for a in attachments if a.get("kind") == "image"]
    step.check(bool(images), "历史中用户消息的附件元数据含 kind 为 image 的图片")
    step.check(all(a.get("mime_type") == "image/png" and text_of(a.get("name")) for a in images),
               "图片元数据带 name 与 mime_type（image/png）")
    allowed = {"name", "mime_type", "kind"}
    step.check(all(set(a) <= allowed for a in images), "图片元数据只含 name、mime_type 与 kind")
    expect_released(step, sid, lease_mark, "图片 Turn 结束与历史读取")

    variants = {image_path, image_path.replace("\\", "/"), json.dumps(image_path)[1:-1]}
    leaked_data = leaked_path = 0
    for line in plugin.raw_since(raw_mark):
        if data in line:
            leaked_data += 1
        if any(v in line for v in variants):
            leaked_path += 1
    step.check(leaked_data == 0, "插件输出给 Hub 的帧中没有图片的 base64 数据（%d 行含有）" % leaked_data)
    step.check(leaked_path == 0, "插件输出给 Hub 的帧中没有附件的本地路径（%d 行含有）" % leaked_path)


@scenario("delete", "删除：delete 成功后推送 session.deleted，会话列表不再包含该会话，且不加载会话",
          deps=("draft",), timeout=90)
def sc_delete(step: Step) -> None:
    ctx = step.ctx
    plugin = step.plugin
    sid = ctx.sid
    step.require(settle_runs(step, sid), "测试会话没有进行中的 Turn")
    mark = plugin.lease.mark()
    ev_mark = plugin.event_mark()
    result = as_dict(step.rpc_ok("controlSession", {"session": ctx.session, "action": "delete"}))
    step.require(result.get("ok") is True, "delete 返回 ok")
    ctx.deleted.add(sid)
    if ctx.subscribed:
        event = session_event_since(step, ev_mark, sid, lambda e: e.get("type") == "session.deleted", 10.0)
        step.check(event is not None, "订阅收到 session.deleted")
        if event is not None:
            step.check(as_dict(ev_payload(event).get("session_hint")).get("change") == "deleted",
                       "session.deleted 的 session_hint.change 为 deleted")
    end = time.monotonic() + 15
    gone = False
    while not gone:
        gone = all(text_of(as_dict(h).get("native_session_id")) != sid for h in as_list(step.rpc_ok("listSessions", {})))
        if gone or time.monotonic() >= end:
            break
        step.sleep(1.0)
    step.check(gone, "listSessions 不再包含已删除的会话")
    expect_not_loaded(step, sid, mark, "delete ")


# ---------------------------------------------------------------------------
# 清理与关闭
# ---------------------------------------------------------------------------


def cleanup_sessions(ctx: Context) -> list[str]:
    """删除本次运行创建的全部会话（含工作目录为一次性项目目录、但没有拿到 ID 的会话）；返回仍未删除的会话 ID。"""
    targets = [sid for sid in ctx.own_ids if sid not in ctx.deleted]
    if not targets and ctx.baseline_ids is None and ctx.prompts_sent == 0:
        return []
    say("== 清理：删除本次运行创建的会话 ==")
    leftovers: list[str] = list(targets)
    for attempt in (1, 2):
        ops = Ops(ctx, 240 * ctx.scale)
        try:
            if ctx.plugin is None or not ctx.plugin.alive():
                ctx.restart_plugin() if ctx.plugin is not None else ctx.start_plugin()
                wait_probe_ready(ops, 90 * ctx.scale)
            hints = [h for h in as_list(ops.rpc_ok("listSessions", {})) if isinstance(h, dict)]
            listed = {text_of(h.get("native_session_id")) for h in hints}
            for hint in hints:
                sid = text_of(hint.get("native_session_id"))
                if same_path(hint.get("cwd"), ctx.project_dir) and sid not in targets and sid not in (ctx.baseline_ids or set()):
                    ctx.register_session(sid)
                    targets.append(sid)
            already_gone = {sid for sid in targets if sid not in listed}
            for sid in targets:
                if sid in already_gone:
                    ctx.deleted.add(sid)
                    continue
                settle_runs(ops, sid)
                frame = ops.rpc("controlSession", {"session": ctx.session_obj(sid), "action": "delete"}, timeout=40)
                if not frame.get("ok") and error_code(frame) == "session_busy":
                    time.sleep(5)
                    settle_runs(ops, sid)
                    frame = ops.rpc("controlSession", {"session": ctx.session_obj(sid), "action": "delete"}, timeout=40)
                if frame.get("ok"):
                    ctx.deleted.add(sid)
                else:
                    say("  删除 %s 失败（%s）：%s" % (ctx.aliases.get(sid, "会话"), error_code(frame), clip(error_message(frame))))
            remaining = {text_of(as_dict(h).get("native_session_id")) for h in as_list(ops.rpc_ok("listSessions", {}))}
            leftovers = [sid for sid in targets if sid in remaining]
            for sid in targets:
                if sid not in remaining:
                    ctx.deleted.add(sid)
            if not leftovers:
                removed = len([sid for sid in targets if sid not in already_gone])
                say("  已删除本次运行创建的全部会话（清理时删除 %d 个）" % removed if removed else "  没有残留的会话")
                return []
        except (SmokeError, OSError) as exc:
            say("  清理第 %d 次尝试未完成：%s" % (attempt, exc))
            leftovers = [sid for sid in targets if sid not in ctx.deleted]
        if attempt == 1:
            # 插件可能卡住或仍持有会话：结束插件进程（kiro-cli 随之退出、释放占用）后重试一次。
            try:
                ctx.restart_plugin()
                wait_probe_ready(Ops(ctx, 120 * ctx.scale), 90 * ctx.scale)
            except (SmokeError, OSError) as exc:
                say("  重启插件失败：%s" % exc)
                break
    return leftovers


def close_step(ctx: Context) -> tuple[str, list[str], float]:
    """unsubscribe、adapter.close，再关闭 stdin，确认插件在 10 秒内退出。返回（结果，失败项，耗时）。"""
    start = time.monotonic()
    failures: list[str] = []
    if ctx.plugin is None:
        return "跳过", ["插件进程未运行"], 0.0
    say("== 场景 close：unsubscribe 与 adapter.close 成功，插件在关闭 stdin 后 10 秒内退出 ==")
    ops = Ops(ctx, 60 * ctx.scale)
    try:
        if ctx.subscribed and ctx.plugin.alive():
            frame = ops.rpc("unsubscribe", {"subscription_id": ctx.sub_id}, timeout=10)
            if not frame.get("ok"):
                failures.append("unsubscribe 返回错误：%s" % clip(error_message(frame)))
        if ctx.plugin.alive():
            frame = ops.rpc("close", {}, timeout=15)
            if not frame.get("ok"):
                failures.append("adapter.close 返回错误：%s" % clip(error_message(frame)))
        else:
            failures.append("adapter.close 之前插件进程已退出")
    except SmokeError as exc:
        failures.append("关闭插件时出错：%s" % exc)
    elapsed = ctx.stop_plugin(grace=10.0)
    if elapsed is None:
        failures.append("插件在关闭 stdin 后 10 秒内没有退出，已强制结束")
    for message in failures:
        ctx.recorder.check("close", "fail", message)
        say("  失败：%s" % message)
    if not failures:
        message = "插件在关闭 stdin 后 %.1f 秒内退出" % elapsed
        ctx.recorder.check("close", "pass", message)
        say("  通过：%s" % message)
    return ("通过" if not failures else "失败"), failures, time.monotonic() - start


def remove_tree(path: str) -> bool:
    for _ in range(10):
        try:
            shutil.rmtree(path)
            return True
        except FileNotFoundError:
            return True
        except OSError:
            time.sleep(1.0)
    return not os.path.exists(path)


# ---------------------------------------------------------------------------
# 命令行
# ---------------------------------------------------------------------------


def default_plugin_path() -> str:
    name = "prism-plugin-kiro" + (".exe" if os.name == "nt" else "")
    return os.path.join(REPO_ROOT, "bin", name)


def parse_args(argv: Optional[list[str]]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        prog="real_smoke.py",
        description="prism-plugin-kiro 真实环境冒烟测试：通过 stdio 驱动本地构建的插件，后端为真实 kiro-cli（会消耗 Kiro 账户额度）。",
        epilog=EPILOG,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--plugin", default=default_plugin_path(),
                        help="插件可执行文件路径（默认为仓库的 bin/prism-plugin-kiro，Windows 上带 .exe；"
                             "先运行 go build -o bin/prism-plugin-kiro.exe ./cmd/kiro-adapter）")
    parser.add_argument("--kiro-cli", default="",
                        help="kiro-cli 可执行文件路径，经 PRISM_KIRO_CLI 传给插件；不指定时由插件自己定位")
    parser.add_argument("--output-dir", default="",
                        help="协议帧与日志的输出目录，必须在插件仓库之外；默认为系统临时目录下的 "
                             "prism-kiro-delivery/real-smoke-<时间戳>")
    parser.add_argument("--only", action="append", default=[], metavar="场景[,场景...]",
                        help="只运行指定场景（可重复或用逗号分隔），自动带上依赖的场景")
    parser.add_argument("--list", action="store_true", help="列出场景、依赖与每个场景的 prompt 数后退出")
    parser.add_argument("--model", default="", help="model 场景切换到的模型 ID（默认取当前模型以外的第一个选项，随后切回）")
    parser.add_argument("--timeout-scale", type=float, default=1.0, help="把每个场景的时限乘以该系数（默认 1.0）")
    return parser.parse_args(argv)


def print_scenarios() -> None:
    print("可用场景（按执行顺序；close 总在最后运行）：")
    width = max(len(sc.name) for sc in SCENARIOS)
    for sc in SCENARIOS:
        deps = "，依赖 " + "、".join(sc.deps) if sc.deps else ""
        print("  %-*s  %d 个 prompt，时限 %3d 秒%s" % (width, sc.name, sc.prompts, int(sc.timeout), deps))
        print("  %-*s  %s" % (width, "", sc.title))
    print("  %-*s  0 个 prompt：unsubscribe、adapter.close，插件在关闭 stdin 后 10 秒内退出" % (width, "close"))
    print("全部运行共发送 %d 个 prompt。" % sum(sc.prompts for sc in SCENARIOS))


def selected_names(values: list[str]) -> list[str]:
    names = []
    for value in values:
        for part in value.split(","):
            part = part.strip()
            if part and part != "close":
                names.append(part)
    return names


# ---------------------------------------------------------------------------
# 主流程
# ---------------------------------------------------------------------------


def run_scenarios(ctx: Context, plan: list[Scenario]) -> tuple[list[dict], bool]:
    results: list[dict] = []
    status: dict[str, str] = {}
    interrupted = False
    for index, sc in enumerate(plan, 1):
        # 依赖的场景失败时仍继续运行（各场景开头用 require 检查自己需要的前提），便于逐个排查；
        # 依赖被跳过、或需要的测试会话不存在时才跳过。
        reason = ""
        skipped_deps = [d for d in sc.deps if status.get(d) == "跳过"]
        failed_deps = [d for d in sc.deps if status.get(d) == "失败"]
        needs_session = sc.name != "draft" and "draft" in {s.name for s in resolve_plan([sc.name])}
        if interrupted:
            reason = "运行已被中断"
        elif ctx.auth_required:
            reason = "Kiro CLI 需要登录"
        elif skipped_deps:
            reason = "依赖的场景 %s 被跳过" % "、".join(skipped_deps)
        elif needs_session and not ctx.session:
            reason = "测试会话未创建（draft 场景没有完成新建）"
        elif sc.prompts and ctx.quota_exhausted:
            reason = "Kiro 账户额度已用尽，不再发送 prompt"
        elif ctx.plugin is None or not ctx.plugin.alive():
            reason = "插件进程已退出"
        if reason:
            status[sc.name] = "跳过"
            ctx.recorder.check(sc.name, "skip", reason)
            say("== [%d/%d] %s：跳过（%s） ==" % (index, len(plan), sc.name, reason))
            results.append({"name": sc.name, "title": sc.title, "result": "跳过", "reason": reason,
                            "duration_s": 0.0, "prompts": 0, "failures": [], "warnings": []})
            continue
        say("== [%d/%d] %s：%s ==" % (index, len(plan), sc.name, sc.title))
        if failed_deps:
            say("  说明：依赖的场景 %s 有失败项，仍继续运行" % "、".join(failed_deps))
        step = Step(ctx, sc)
        start = time.monotonic()
        try:
            sc.func(step)
        except CheckFailed:
            pass  # 失败项已由 require 记录
        except AuthRequired as exc:
            ctx.auth_required = True
            step.check(False, str(exc))
        except QuotaExhausted as exc:
            ctx.quota_exhausted = True
            step.check(False, str(exc))
        except SmokeError as exc:
            step.check(False, str(exc))
        except KeyboardInterrupt:
            interrupted = True
            step.check(False, "运行被用户中断（Ctrl+C）")
        except Exception as exc:  # noqa: BLE001 - 脚本自身的错误也要进入结果并继续清理
            with open(ctx.recorder.path("traceback-%s.txt" % sc.name), "w", encoding="utf-8") as f:
                f.write(traceback.format_exc())
            step.check(False, "脚本异常：%s: %s（堆栈见输出目录 traceback-%s.txt）" % (type(exc).__name__, clip(str(exc)), sc.name))
        if sc.prompts and ctx.sid and not interrupted:
            try:
                if not settle_runs(Ops(ctx, 90 * ctx.scale), ctx.sid):
                    step.warn("场景结束时测试会话仍有未结束的 Turn")
            except KeyboardInterrupt:
                interrupted = True
            except SmokeError as exc:
                step.warn("结束进行中的 Turn 时出错：%s" % exc)
        result = "通过" if not step.failures else "失败"
        status[sc.name] = result
        duration = time.monotonic() - start
        say("== %s：%s（%.1f 秒，发送 %d 个 prompt） ==" % (sc.name, result, duration, step.prompts))
        results.append({"name": sc.name, "title": sc.title, "result": result, "duration_s": round(duration, 1),
                        "prompts": step.prompts, "failures": [REDACT(m) for m in step.failures],
                        "warnings": [REDACT(m) for m in step.warnings]})
    return results, interrupted


def read_package_version() -> str:
    try:
        with open(os.path.join(REPO_ROOT, "package.json"), encoding="utf-8") as f:
            return text_of(json.load(f).get("version"))
    except (OSError, ValueError, AttributeError):
        return ""


def main(argv: Optional[list[str]] = None) -> int:
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(errors="replace")
        except (AttributeError, ValueError):
            pass
    args = parse_args(argv)
    if args.list:
        print_scenarios()
        return EXIT_OK

    known = {sc.name for sc in SCENARIOS}
    names = selected_names(args.only)
    if not names:
        # 不带 --only 时运行全部场景；--only close 只运行 probe 与 close。
        names = ["probe"] if args.only else [sc.name for sc in SCENARIOS]
    unknown = [n for n in names if n not in known]
    if unknown:
        print("错误：未知场景 %s；可选：%s" % ("、".join(unknown), "、".join(sc.name for sc in SCENARIOS)), file=sys.stderr)
        return EXIT_USAGE
    if args.timeout_scale <= 0:
        print("错误：--timeout-scale 必须大于 0", file=sys.stderr)
        return EXIT_USAGE

    home = os.path.expanduser("~")
    temp = tempfile.gettempdir()
    for path, placeholder in ((home, "~"), (os.path.realpath(home), "~"), (temp, "<临时目录>"),
                              (os.path.realpath(temp), "<临时目录>"), (REPO_ROOT, "<插件仓库>")):
        REDACT.add(path, placeholder)

    plugin_path = os.path.abspath(args.plugin)
    if os.name == "nt" and not os.path.exists(plugin_path) and os.path.exists(plugin_path + ".exe"):
        plugin_path += ".exe"
    if not os.path.isfile(plugin_path):
        say("错误：找不到插件可执行文件；请先构建（go build -o bin/prism-plugin-kiro%s ./cmd/kiro-adapter），或用 --plugin 指定"
            % (".exe" if os.name == "nt" else ""))
        return EXIT_USAGE
    REDACT.add(plugin_path, "<插件可执行文件>")
    env = dict(os.environ)
    env["PRISM_PLUGIN_PROTOCOL_VERSION"] = PROTOCOL_VERSION
    if args.kiro_cli:
        kiro_cli = os.path.abspath(args.kiro_cli)
        if not os.path.isfile(kiro_cli):
            say("错误：--kiro-cli 指定的文件不存在")
            return EXIT_USAGE
        env["PRISM_KIRO_CLI"] = kiro_cli
        kiro_note = "经 --kiro-cli 指定（PRISM_KIRO_CLI）"
    elif env.get("PRISM_KIRO_CLI"):
        kiro_note = "沿用环境变量 PRISM_KIRO_CLI"
    else:
        kiro_note = "由插件自行定位"

    out_dir = args.output_dir or os.path.join(temp, "prism-kiro-delivery", "real-smoke-" + time.strftime("%Y%m%d-%H%M%S"))
    out_dir = os.path.abspath(out_dir)
    for root in find_repo_roots():
        if is_within(root, out_dir):
            say("错误：输出目录位于插件仓库之内；协议帧可能含隐私数据，请改用仓库之外的目录")
            return EXIT_USAGE
    os.makedirs(out_dir, exist_ok=True)
    out_dir = os.path.realpath(out_dir)
    project_dir = os.path.realpath(tempfile.mkdtemp(prefix="prism-kiro-smoke-"))
    REDACT.add(project_dir, "<项目目录>")
    # 输出目录只以家目录或临时目录为前缀显示（例如 <临时目录>\prism-kiro-delivery\real-smoke-…），否则只显示目录名。
    shown = REDACT(out_dir)
    out_label = shown if shown != out_dir else "…%s%s" % (os.sep, os.path.basename(out_dir))

    plan = resolve_plan(names)
    planned_prompts = sum(sc.prompts for sc in plan)
    senders = [sc.name for sc in plan if sc.prompts]
    say("输出目录：%s" % out_label)
    say("本次运行 %d 个场景（%s），共将发送 %d 个 prompt%s" % (
        len(plan), "、".join(sc.name for sc in plan), planned_prompts,
        "（%s %s1 个）" % ("、".join(senders), "各 " if len(senders) > 1 else "") if senders else ""))
    say("一次性项目目录已创建（结束时删除）；kiro-cli：%s" % kiro_note)

    recorder = Recorder(out_dir)
    ctx = Context(args, recorder, out_dir, project_dir, plugin_path, env)
    started_at = utc_now()
    results: list[dict] = []
    interrupted = False
    leftovers: list[str] = []
    close_result = ("跳过", [], 0.0)
    try:
        ctx.start_plugin()
        results, interrupted = run_scenarios(ctx, plan)
    except KeyboardInterrupt:
        interrupted = True
        say("运行被用户中断，开始清理")
    except OSError as exc:
        say("错误：无法启动插件：%s" % exc)
        results.append({"name": "probe", "title": "启动插件", "result": "失败", "duration_s": 0.0, "prompts": 0,
                        "failures": ["无法启动插件：%s" % exc], "warnings": []})
    finally:
        try:
            leftovers = cleanup_sessions(ctx)
            close_result = close_step(ctx)
        except KeyboardInterrupt:
            say("清理被用户中断")
            leftovers = [sid for sid in ctx.own_ids if sid not in ctx.deleted]
            if ctx.plugin is not None:
                ctx.plugin.kill()
                ctx.stop_plugin(grace=1.0)
        project_removed = remove_tree(project_dir)

    violations = sorted(set(ctx.violations))
    for message in violations:
        say("协议违规：%s" % message)
    if leftovers:
        recorder.write_json("leftovers.json", {"sessions": leftovers, "note": "冒烟创建但未确认删除的会话，请手动删除"})
        say("警告：仍有 %d 个本次创建的会话未确认删除，会话 ID 见输出目录中的 leftovers.json" % len(leftovers))
    if not project_removed:
        say("警告：一次性项目目录未能删除，请稍后手动删除（位于系统临时目录，名称以 prism-kiro-smoke- 开头）")

    passed = sum(1 for r in results if r["result"] == "通过")
    failed = sum(1 for r in results if r["result"] == "失败")
    skipped = sum(1 for r in results if r["result"] == "跳过")
    say("==== 结果 ====")
    for r in results:
        say("  %-10s %s  %6.1f 秒  %d 个 prompt%s" % (
            r["name"], r["result"], r["duration_s"], r["prompts"], "（%s）" % r.get("reason") if r.get("reason") else ""))
    say("  %-10s %s  %6.1f 秒  0 个 prompt" % ("close", close_result[0], close_result[2]))
    say("共发送 %d 个 prompt；通过 %d，失败 %d，跳过 %d；协议违规 %d 项；残留会话 %d 个"
        % (ctx.prompts_sent, passed, failed, skipped, len(violations), len(leftovers)))

    if ctx.auth_required:
        code = EXIT_AUTH
        say("Kiro CLI 需要登录：请在自己的终端运行 kiro-cli login，完成后重新运行冒烟")
    elif ctx.quota_exhausted:
        code = EXIT_QUOTA
        say("Kiro 账户额度已用尽：已停止发送 prompt 并完成清理")
    elif interrupted or failed or skipped or violations or leftovers or close_result[0] != "通过":
        code = EXIT_FAILED
    else:
        code = EXIT_OK
    recorder.write_json("summary.json", {
        "started_at": started_at,
        "finished_at": utc_now(),
        "python": sys.version.split()[0],
        "platform": sys.platform,
        "plugin_version": read_package_version(),
        "kiro_cli_version": ctx.kiro_version,
        "prompts_planned": planned_prompts,
        "prompts_sent": ctx.prompts_sent,
        "scenarios": results,
        "close": {"result": close_result[0], "failures": close_result[1]},
        "protocol_violations": violations,
        "leftover_sessions": len(leftovers),
        "project_dir_removed": project_removed,
        "exit_code": code,
    })
    recorder.close()
    say("输出目录：%s（summary.json、checks.jsonl、plugin-frames-*.jsonl、plugin-stderr-*.log）" % out_label)
    return code


if __name__ == "__main__":
    sys.exit(main())
