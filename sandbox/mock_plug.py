#!/usr/bin/env python3
"""Stage-A authenticated HTTP-to-virsh mock smart plug for banzai-edge.

Strictly pure Python 3 stdlib. Exposes hard AC power control ONLY for the
allowlisted front domains (front-a, front-b) over the Stage-A br-uplink
interface (default 10.250.0.1:18080).
"""

import argparse
import hmac
import http.server
import json
import os
import pathlib
import re
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import threading
from urllib.parse import urlsplit

DEFAULT_BIND = "10.250.0.1"
DEFAULT_PORT = 18080
DEFAULT_ALLOW_IPS = "10.250.0.2,127.0.0.1"
DEFAULT_URI = "qemu:///system"
DEFAULT_TOKEN_FILE = "/var/lib/libvirt/images/banzai/plug.token"
DEFAULT_ALLOWED_NODES = "front-a,front-b"

ALLOWED_NODES_CAP = frozenset({"front-a", "front-b"})
MAX_BODY_BYTES = 4096
MAX_CHUNK_LINE_BYTES = 256
MAX_TRAILER_BYTES = 4096
MAX_TRAILER_LINES = 32
SOCKET_TIMEOUT_SECONDS = 5.0
VIRSH_TIMEOUT_SECONDS = 15

NODE_ACTION_RE = re.compile(r"^/v1/nodes/([^/]+)/(status|off|on)$")
TRAVERSAL_RE = re.compile(r"(\.\.|\\|\x00|%2e|%2f|%5c)", re.IGNORECASE)
CHUNK_SIZE_RE = re.compile(r"^[0-9a-fA-F]+$")
CONTENT_LENGTH_RE = re.compile(r"^[0-9]+$")


class VirshError(RuntimeError):
    """Raised when a virsh invocation fails, times out, or disagrees with expected state."""


def parse_allow_ips(raw: str) -> frozenset[str]:
    ips = frozenset(item.strip() for item in raw.split(",") if item.strip())
    if not ips:
        raise ValueError("--allow-ip must contain at least one IP address")
    return ips


def parse_allowed_nodes(raw: str) -> frozenset[str]:
    requested = frozenset(item.strip() for item in raw.split(",") if item.strip())
    if not requested:
        raise ValueError("--allowed-nodes must contain at least one node")
    disallowed = sorted(requested - ALLOWED_NODES_CAP)
    if disallowed:
        raise ValueError(
            f"--allowed-nodes cannot include non-front node(s): {', '.join(disallowed)}; "
            f"permitted cap is {', '.join(sorted(ALLOWED_NODES_CAP))}"
        )
    return requested


def init_token_file(token_path: str, force: bool = False) -> pathlib.Path:
    """Atomically create a 64-hex-char Bearer token file with mode 0600."""
    path = pathlib.Path(token_path)
    path.parent.mkdir(parents=True, exist_ok=True)
    token = secrets.token_hex(32) + "\n"
    data = token.encode("ascii")

    if not force:
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        try:
            fd = os.open(str(path), flags, 0o600)
        except FileExistsError as exc:
            raise FileExistsError(
                f"token file already exists: {path} (pass --force to overwrite)"
            ) from exc
        try:
            os.fchmod(fd, 0o600)
            os.write(fd, data)
        finally:
            os.close(fd)
        return path

    fd, tmp_name = tempfile.mkstemp(prefix=".plug.token.", dir=str(path.parent))
    try:
        os.fchmod(fd, 0o600)
        os.write(fd, data)
        os.close(fd)
        fd = -1
        os.replace(tmp_name, str(path))
        os.chmod(str(path), 0o600)
    except Exception:
        if fd >= 0:
            os.close(fd)
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise
    return path


def load_token(token_file: str, env_var: str = "PLUG_AUTH_TOKEN") -> str:
    """Load Bearer token from env var or token file; fail closed if empty/missing/unreadable."""
    if env_var in os.environ:
        token = os.environ[env_var].strip()
        if not token:
            raise ValueError(f"{env_var} environment variable is set but empty")
        return token

    path = pathlib.Path(token_file)
    try:
        content = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise ValueError(f"failed to read token file {path}: {exc}") from exc

    token = content.strip()
    if not token:
        raise ValueError(f"token file is empty: {path}")
    return token


class VirshController:
    """Minimal wrapper around virsh -c <uri> with shell=False and explicit timeout."""

    def __init__(self, uri: str = DEFAULT_URI, timeout: float = VIRSH_TIMEOUT_SECONDS) -> None:
        self.uri = uri
        self.timeout = timeout

    def _run(self, *args: str) -> str:
        cmd = ["virsh", "-c", self.uri, *args]
        try:
            proc = subprocess.run(
                cmd,
                shell=False,
                timeout=self.timeout,
                capture_output=True,
                text=True,
                check=False,
            )
        except subprocess.TimeoutExpired as exc:
            raise VirshError(f"virsh {' '.join(args)} timed out after {self.timeout}s") from exc
        except OSError as exc:
            raise VirshError(f"failed to execute virsh: {exc}") from exc

        if proc.returncode != 0:
            detail = (proc.stderr or proc.stdout).strip() or f"exit {proc.returncode}"
            raise VirshError(f"virsh {' '.join(args)} failed: {detail}")
        return proc.stdout

    def domstate(self, node: str) -> str:
        out = self._run("domstate", node)
        lines = [line.strip() for line in out.replace("\r", "").splitlines() if line.strip()]
        if not lines:
            raise VirshError(f"virsh domstate {node} returned empty output")
        return lines[0]

    def destroy(self, node: str) -> None:
        self._run("destroy", node)

    def start(self, node: str) -> None:
        self._run("start", node)


def map_power(domstate: str) -> str:
    return "on" if domstate == "running" else "off"


class PlugServer(http.server.ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(
        self,
        server_address: tuple[str, int],
        handler_class: type[http.server.BaseHTTPRequestHandler],
        *,
        token: str,
        allow_ips: frozenset[str],
        allowed_nodes: frozenset[str],
        controller: VirshController,
    ) -> None:
        super().__init__(server_address, handler_class)
        self.token = token
        self.allow_ips = allow_ips
        self.allowed_nodes = allowed_nodes
        self.controller = controller
        self.node_locks: dict[str, threading.Lock] = {
            node: threading.Lock() for node in allowed_nodes
        }


class PlugRequestHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    timeout = SOCKET_TIMEOUT_SECONDS
    server: PlugServer

    def log_message(self, format: str, *args) -> None:  # noqa: A002
        # Never log Authorization headers or secrets.
        sys.stderr.write(f"[mock_plug] {self.client_address[0]} - {format % args}\n")

    def _send_json(self, status: int, payload: dict) -> None:
        self.close_connection = True
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)

    def _check_peer(self) -> bool:
        peer_ip = self.client_address[0]
        if peer_ip not in self.server.allow_ips:
            self._send_json(403, {"error": "forbidden peer ip"})
            return False
        return True

    def _read_exact(self, n: int) -> bytes | None:
        remaining = n
        chunks: list[bytes] = []
        while remaining > 0:
            data = self.rfile.read(remaining)
            if not data:
                return None
            chunks.append(data)
            remaining -= len(data)
        return b"".join(chunks)

    def _read_chunked_body(self) -> bool:
        total_bytes = 0
        while True:
            line = self.rfile.readline(MAX_CHUNK_LINE_BYTES)
            if not line or not line.endswith(b"\n"):
                self._send_json(400, {"error": "malformed or overlong chunk size line"})
                return False
            header_bytes = line.rstrip(b"\r\n")
            size_part = header_bytes.split(b";", 1)[0].strip()
            try:
                size_hex = size_part.decode("ascii")
            except UnicodeDecodeError:
                self._send_json(400, {"error": "invalid chunk size encoding"})
                return False
            if not CHUNK_SIZE_RE.match(size_hex):
                self._send_json(400, {"error": "invalid chunk size"})
                return False
            chunk_size = int(size_hex, 16)
            if chunk_size == 0:
                trailer_bytes = 0
                trailer_lines = 0
                while True:
                    tline = self.rfile.readline(MAX_TRAILER_BYTES + 2)
                    if not tline:
                        self._send_json(400, {"error": "truncated chunked trailers"})
                        return False
                    if tline in (b"\r\n", b"\n"):
                        return True
                    trailer_lines += 1
                    trailer_bytes += len(tline)
                    if trailer_lines > MAX_TRAILER_LINES or trailer_bytes > MAX_TRAILER_BYTES:
                        self._send_json(413, {"error": "chunked trailers exceed limit"})
                        return False
            if total_bytes + chunk_size > MAX_BODY_BYTES:
                self._send_json(413, {"error": f"request body exceeds {MAX_BODY_BYTES} bytes"})
                return False
            if chunk_size > 0:
                payload = self._read_exact(chunk_size)
                if payload is None:
                    self._send_json(400, {"error": "truncated chunk body"})
                    return False
            crlf = self._read_exact(2)
            if crlf != b"\r\n":
                self._send_json(400, {"error": "malformed chunk terminator"})
                return False
            total_bytes += chunk_size

    def _check_body_size(self) -> bool:
        try:
            cl_headers = self.headers.get_all("Content-Length") or []
            te_headers = self.headers.get_all("Transfer-Encoding") or []

            if cl_headers and te_headers:
                self._send_json(400, {"error": "conflicting Content-Length and Transfer-Encoding"})
                return False

            if len(cl_headers) > 1:
                self._send_json(400, {"error": "multiple Content-Length headers"})
                return False

            if te_headers:
                codings: list[str] = []
                for value in te_headers:
                    parts = value.split(",")
                    for part in parts:
                        coding = part.strip().lower()
                        if not coding:
                            self._send_json(400, {"error": "empty Transfer-Encoding coding"})
                            return False
                        codings.append(coding)
                if not codings:
                    self._send_json(400, {"error": "empty Transfer-Encoding header"})
                    return False
                if len(codings) > 1 and "chunked" in codings:
                    self._send_json(400, {"error": "duplicate or combined chunked Transfer-Encoding"})
                    return False
                if codings != ["chunked"]:
                    self._send_json(501, {"error": "unsupported Transfer-Encoding"})
                    return False
                return self._read_chunked_body()

            if not cl_headers:
                return True

            raw_len = cl_headers[0].strip()
            if not CONTENT_LENGTH_RE.match(raw_len):
                self._send_json(400, {"error": "invalid Content-Length"})
                return False
            length = int(raw_len)
            if length > MAX_BODY_BYTES:
                self._send_json(413, {"error": f"request body exceeds {MAX_BODY_BYTES} bytes"})
                return False
            if length > 0:
                if self._read_exact(length) is None:
                    self._send_json(400, {"error": "truncated request body"})
                    return False
            return True
        except (TimeoutError, socket.timeout):
            self._send_json(408, {"error": "request body timeout"})
            return False

    def _check_auth(self) -> bool:
        auth_header = self.headers.get("Authorization", "")
        prefix = "Bearer "
        if not auth_header.startswith(prefix):
            self._send_json(401, {"error": "missing or invalid bearer token"})
            return False
        presented = auth_header[len(prefix) :].strip()
        if not presented or not hmac.compare_digest(
            presented.encode("utf-8"), self.server.token.encode("utf-8")
        ):
            self._send_json(401, {"error": "missing or invalid bearer token"})
            return False
        return True

    def _raw_path(self) -> str:
        return urlsplit(self.path).path

    def _dispatch(self, method: str) -> None:
        if not self._check_peer():
            return
        if not self._check_body_size():
            return

        raw_path = self._raw_path()
        if TRAVERSAL_RE.search(raw_path):
            if raw_path.startswith("/v1/"):
                if not self._check_auth():
                    return
            self._send_json(403, {"error": "forbidden path"})
            return

        if raw_path == "/healthz":
            if method != "GET":
                self._send_json(405, {"error": "method not allowed"})
                return
            self._send_json(
                200,
                {"ok": True, "nodes": sorted(self.server.allowed_nodes)},
            )
            return

        if not raw_path.startswith("/v1/"):
            self._send_json(404, {"error": "not found"})
            return

        if not self._check_auth():
            return

        match = NODE_ACTION_RE.match(raw_path)
        if not match:
            self._send_json(404, {"error": "not found"})
            return

        node, action = match.group(1), match.group(2)
        if node not in self.server.allowed_nodes:
            self._send_json(403, {"error": "node not allowed"})
            return

        if action == "status":
            if method != "GET":
                self._send_json(405, {"error": "method not allowed"})
                return
            self._handle_status(node)
        elif action == "off":
            if method != "POST":
                self._send_json(405, {"error": "method not allowed"})
                return
            self._handle_power_off(node)
        elif action == "on":
            if method != "POST":
                self._send_json(405, {"error": "method not allowed"})
                return
            self._handle_power_on(node)

    def _handle_status(self, node: str) -> None:
        try:
            state = self.server.controller.domstate(node)
        except VirshError as exc:
            self._send_json(502, {"error": str(exc)})
            return
        self._send_json(200, {"node": node, "power": map_power(state), "domstate": state})

    def _handle_power_off(self, node: str) -> None:
        lock = self.server.node_locks[node]
        with lock:
            try:
                state = self.server.controller.domstate(node)
                if state == "shut off":
                    self._send_json(
                        200,
                        {"node": node, "action": "off", "power": "off", "changed": False},
                    )
                    return
                self.server.controller.destroy(node)
                after = self.server.controller.domstate(node)
                if after != "shut off":
                    self._send_json(
                        502,
                        {"error": f"post-destroy domstate mismatch for {node}: {after}"},
                    )
                    return
            except VirshError as exc:
                self._send_json(502, {"error": str(exc)})
                return
        self._send_json(
            200,
            {"node": node, "action": "off", "power": "off", "changed": True},
        )

    def _handle_power_on(self, node: str) -> None:
        lock = self.server.node_locks[node]
        with lock:
            try:
                state = self.server.controller.domstate(node)
                if state == "running":
                    self._send_json(
                        200,
                        {"node": node, "action": "on", "power": "on", "changed": False},
                    )
                    return
                self.server.controller.start(node)
                after = self.server.controller.domstate(node)
                if after != "running":
                    self._send_json(
                        502,
                        {"error": f"post-start domstate mismatch for {node}: {after}"},
                    )
                    return
            except VirshError as exc:
                self._send_json(502, {"error": str(exc)})
                return
        self._send_json(
            200,
            {"node": node, "action": "on", "power": "on", "changed": True},
        )

    def do_GET(self) -> None:  # noqa: N802
        self._dispatch("GET")

    def do_POST(self) -> None:  # noqa: N802
        self._dispatch("POST")

    def do_PUT(self) -> None:  # noqa: N802
        self._dispatch("PUT")

    def do_DELETE(self) -> None:  # noqa: N802
        self._dispatch("DELETE")


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Stage-A authenticated mock smart plug")
    parser.add_argument("--bind", default=DEFAULT_BIND, help=f"Bind IP (default: {DEFAULT_BIND})")
    parser.add_argument(
        "--port", type=int, default=DEFAULT_PORT, help=f"Bind port (default: {DEFAULT_PORT})"
    )
    parser.add_argument(
        "--allow-ip",
        default=DEFAULT_ALLOW_IPS,
        help=f"Comma-separated allowed peer IPs (default: {DEFAULT_ALLOW_IPS})",
    )
    parser.add_argument("--uri", default=DEFAULT_URI, help=f"libvirt URI (default: {DEFAULT_URI})")
    parser.add_argument(
        "--token-file",
        default=DEFAULT_TOKEN_FILE,
        help=f"Path to Bearer token file (default: {DEFAULT_TOKEN_FILE})",
    )
    parser.add_argument(
        "--allowed-nodes",
        default=DEFAULT_ALLOWED_NODES,
        help=f"Subset of front nodes to allow (default: {DEFAULT_ALLOWED_NODES})",
    )
    parser.add_argument(
        "--init-token",
        action="store_true",
        help="Atomically create a 0600 Bearer token file at --token-file and exit",
    )
    parser.add_argument(
        "--force",
        action="store_true",
        help="Allow --init-token to overwrite an existing token file",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    if args.init_token:
        try:
            path = init_token_file(args.token_file, force=args.force)
        except (OSError, ValueError) as exc:
            sys.stderr.write(f"error: {exc}\n")
            return 1
        print(f"initialized token file: {path} (mode 0600)")
        return 0

    try:
        allow_ips = parse_allow_ips(args.allow_ip)
        allowed_nodes = parse_allowed_nodes(args.allowed_nodes)
        token = load_token(args.token_file)
    except ValueError as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 1

    controller = VirshController(uri=args.uri)
    server = PlugServer(
        (args.bind, args.port),
        PlugRequestHandler,
        token=token,
        allow_ips=allow_ips,
        allowed_nodes=allowed_nodes,
        controller=controller,
    )

    shutdown_started = threading.Event()

    def _handle_signal(signum, _frame) -> None:
        if shutdown_started.is_set():
            return
        shutdown_started.set()
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, _handle_signal)
    signal.signal(signal.SIGINT, _handle_signal)

    print(
        f"mock_plug listening on {args.bind}:{args.port} "
        f"(nodes={','.join(sorted(allowed_nodes))}, allow_ip={','.join(sorted(allow_ips))})",
        flush=True,
    )
    try:
        server.serve_forever(poll_interval=0.2)
    finally:
        server.server_close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
