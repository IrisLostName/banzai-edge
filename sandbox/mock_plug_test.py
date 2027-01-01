#!/usr/bin/env python3
"""Pure-stdlib unit tests for sandbox/mock_plug.py."""

import http.client
import json
import os
import pathlib
import socket
import stat
import sys
import tempfile
import threading
import time
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import mock_plug  # noqa: E402


class FakeVirsh:
    """In-memory stand-in for VirshController tracking calls and concurrency."""

    def __init__(self, states: dict[str, str] | None = None) -> None:
        self.states: dict[str, str] = dict(states or {"front-a": "running", "front-b": "shut off"})
        self.calls: list[tuple[str, str]] = []
        self.fail_on: dict[tuple[str, str], str] = {}
        self.post_action_override: dict[str, str] = {}
        self.destroy_delay: float = 0.0
        self._meta_lock = threading.Lock()
        self._active_by_node: dict[str, int] = {}
        self.max_concurrent_by_node: dict[str, int] = {}

    def _record(self, op: str, node: str) -> None:
        with self._meta_lock:
            self.calls.append((op, node))
            err = self.fail_on.get((op, node))
        if err is not None:
            raise mock_plug.VirshError(err)

    def _enter(self, node: str) -> None:
        with self._meta_lock:
            cur = self._active_by_node.get(node, 0) + 1
            self._active_by_node[node] = cur
            prev_max = self.max_concurrent_by_node.get(node, 0)
            if cur > prev_max:
                self.max_concurrent_by_node[node] = cur

    def _exit(self, node: str) -> None:
        with self._meta_lock:
            self._active_by_node[node] = max(0, self._active_by_node.get(node, 1) - 1)

    def domstate(self, node: str) -> str:
        self._record("domstate", node)
        with self._meta_lock:
            return self.states[node]

    def destroy(self, node: str) -> None:
        self._enter(node)
        try:
            self._record("destroy", node)
            if self.destroy_delay > 0:
                time.sleep(self.destroy_delay)
            with self._meta_lock:
                self.states[node] = self.post_action_override.get(node, "shut off")
        finally:
            self._exit(node)

    def start(self, node: str) -> None:
        self._enter(node)
        try:
            self._record("start", node)
            with self._meta_lock:
                self.states[node] = self.post_action_override.get(node, "running")
        finally:
            self._exit(node)


class MockPlugTest(unittest.TestCase):
    TOKEN = "a" * 64

    def _start_server(
        self,
        *,
        allow_ips: frozenset[str] = frozenset({"127.0.0.1"}),
        allowed_nodes: frozenset[str] = frozenset({"front-a", "front-b"}),
        controller: FakeVirsh | None = None,
    ) -> tuple[mock_plug.PlugServer, FakeVirsh, threading.Thread, int]:
        ctrl = controller if controller is not None else FakeVirsh()
        server = mock_plug.PlugServer(
            ("127.0.0.1", 0),
            mock_plug.PlugRequestHandler,
            token=self.TOKEN,
            allow_ips=allow_ips,
            allowed_nodes=allowed_nodes,
            controller=ctrl,  # type: ignore[arg-type]
        )
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        return server, ctrl, thread, port

    def _request(
        self,
        port: int,
        method: str,
        path: str,
        *,
        token: str | None = None,
        headers: dict[str, str] | None = None,
        body: bytes | None = None,
    ) -> tuple[int, dict]:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
        req_headers = dict(headers or {})
        if token is not None:
            req_headers["Authorization"] = f"Bearer {token}"
        try:
            conn.request(method, path, body=body, headers=req_headers)
            resp = conn.getresponse()
            raw = resp.read().decode("utf-8")
            return resp.status, json.loads(raw)
        finally:
            conn.close()

    def _stop_server(self, server: mock_plug.PlugServer, thread: threading.Thread) -> None:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)

    def test_init_token_atomic_and_permissions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            token_path = os.path.join(tmp, "plug.token")
            mock_plug.init_token_file(token_path)
            mode = stat.S_IMODE(os.stat(token_path).st_mode)
            self.assertEqual(mode, 0o600)
            first = pathlib.Path(token_path).read_text(encoding="utf-8").strip()
            self.assertEqual(len(first), 64)
            int(first, 16)

            with self.assertRaises(FileExistsError):
                mock_plug.init_token_file(token_path, force=False)

            mock_plug.init_token_file(token_path, force=True)
            second = pathlib.Path(token_path).read_text(encoding="utf-8").strip()
            self.assertEqual(len(second), 64)
            self.assertNotEqual(first, second)
            self.assertEqual(stat.S_IMODE(os.stat(token_path).st_mode), 0o600)

    def test_fail_closed_token_loading(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            missing = os.path.join(tmp, "missing.token")
            old_env = os.environ.pop("PLUG_AUTH_TOKEN", None)
            try:
                with self.assertRaises(ValueError):
                    mock_plug.load_token(missing)
                empty = os.path.join(tmp, "empty.token")
                pathlib.Path(empty).write_text("  \n", encoding="utf-8")
                with self.assertRaises(ValueError):
                    mock_plug.load_token(empty)
                os.environ["PLUG_AUTH_TOKEN"] = "   "
                with self.assertRaises(ValueError):
                    mock_plug.load_token(missing)
            finally:
                os.environ.pop("PLUG_AUTH_TOKEN", None)
                if old_env is not None:
                    os.environ["PLUG_AUTH_TOKEN"] = old_env

    def test_allowed_nodes_cannot_widen_beyond_front_nodes(self) -> None:
        with self.assertRaises(ValueError):
            mock_plug.parse_allowed_nodes("front-a,backend")
        with self.assertRaises(ValueError):
            mock_plug.parse_allowed_nodes("gw-ctrl")
        with self.assertRaises(ValueError):
            mock_plug.parse_allowed_nodes("*")
        self.assertEqual(
            mock_plug.parse_allowed_nodes("front-a"),
            frozenset({"front-a"}),
        )

    def test_healthz_and_auth_failures(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            code, data = self._request(port, "GET", "/healthz")
            self.assertEqual(code, 200)
            self.assertEqual(data, {"ok": True, "nodes": ["front-a", "front-b"]})

            code, _ = self._request(port, "GET", "/v1/nodes/front-a/status")
            self.assertEqual(code, 401)

            code, _ = self._request(port, "GET", "/v1/nodes/front-a/status", token="wrong")
            self.assertEqual(code, 401)

            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_disallowed_peer_ip_returns_403_before_auth_or_virsh(self) -> None:
        server, ctrl, thread, port = self._start_server(allow_ips=frozenset({"10.250.0.2"}))
        try:
            code, _ = self._request(port, "GET", "/healthz")
            self.assertEqual(code, 403)
            code, _ = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            self.assertEqual(code, 403)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_disallowed_nodes_and_traversal_never_invoke_virsh(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            for path in (
                "/v1/nodes/gw-ctrl/off",
                "/v1/nodes/backend/off",
                "/v1/nodes/unknown/status",
                "/v1/nodes/../backend/off",
                "/v1/nodes/%2e%2e/backend/off",
                "/v1/nodes/front-a%2f..%2fbackend/off",
            ):
                code, _ = self._request(port, "POST", path, token=self.TOKEN)
                self.assertIn(code, (403, 404), f"unexpected status {code} for {path}")
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_status_and_idempotent_off_on(self) -> None:
        ctrl = FakeVirsh({"front-a": "running", "front-b": "shut off"})
        server, _, thread, port = self._start_server(controller=ctrl)
        try:
            code, data = self._request(port, "GET", "/v1/nodes/front-a/status", token=self.TOKEN)
            self.assertEqual(code, 200)
            self.assertEqual(data, {"node": "front-a", "power": "on", "domstate": "running"})

            code, data = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            self.assertEqual(code, 200)
            self.assertEqual(data, {"node": "front-a", "action": "off", "power": "off", "changed": True})

            code, data = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            self.assertEqual(code, 200)
            self.assertEqual(data, {"node": "front-a", "action": "off", "power": "off", "changed": False})

            code, data = self._request(port, "POST", "/v1/nodes/front-a/on", token=self.TOKEN)
            self.assertEqual(code, 200)
            self.assertEqual(data, {"node": "front-a", "action": "on", "power": "on", "changed": True})

            code, data = self._request(port, "POST", "/v1/nodes/front-a/on", token=self.TOKEN)
            self.assertEqual(code, 200)
            self.assertEqual(data, {"node": "front-a", "action": "on", "power": "on", "changed": False})
        finally:
            self._stop_server(server, thread)

    def test_virsh_error_and_mismatch_return_502(self) -> None:
        ctrl = FakeVirsh({"front-a": "running", "front-b": "shut off"})
        ctrl.fail_on[("destroy", "front-a")] = "virsh destroy failed: boom"
        server, _, thread, port = self._start_server(controller=ctrl)
        try:
            code, data = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            self.assertEqual(code, 502)
            self.assertIn("boom", data["error"])

            ctrl.fail_on.clear()
            ctrl.post_action_override["front-a"] = "paused"
            code, data = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            self.assertEqual(code, 502)
            self.assertIn("mismatch", data["error"])
        finally:
            self._stop_server(server, thread)

    def test_oversized_body_returns_413(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            code, _ = self._request(
                port,
                "POST",
                "/v1/nodes/front-a/off",
                token=self.TOKEN,
                body=b"x" * 4097,
            )
            self.assertEqual(code, 413)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def _raw_http_request(self, port: int, raw: bytes) -> tuple[int, dict]:
        with socket.create_connection(("127.0.0.1", port), timeout=5) as sock:
            sock.settimeout(5)
            sock.sendall(raw)
            chunks: list[bytes] = []
            while True:
                data = sock.recv(4096)
                if not data:
                    break
                chunks.append(data)
        resp = b"".join(chunks)
        head, _, body = resp.partition(b"\r\n\r\n")
        status_line = head.split(b"\r\n", 1)[0].decode("ascii")
        code = int(status_line.split(" ", 2)[1])
        return code, json.loads(body.decode("utf-8"))

    @staticmethod
    def _encode_chunked(parts: list[bytes]) -> bytes:
        out = bytearray()
        for part in parts:
            out.extend(f"{len(part):x}\r\n".encode("ascii"))
            out.extend(part)
            out.extend(b"\r\n")
        out.extend(b"0\r\n\r\n")
        return bytes(out)

    def test_chunked_single_oversized_returns_413(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            body = self._encode_chunked([b"x" * 5000])
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Transfer-Encoding: chunked\r\n"
                f"Connection: close\r\n\r\n"
            ).encode("ascii") + body
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 413)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_chunked_multi_oversized_returns_413(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            body = self._encode_chunked([b"a" * 2000, b"b" * 2000, b"c" * 1000])
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Transfer-Encoding: chunked\r\n"
                f"Connection: close\r\n\r\n"
            ).encode("ascii") + body
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 413)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_chunked_valid_small_body_returns_200(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            body = self._encode_chunked([b"hello-world-1234"])
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Transfer-Encoding: chunked\r\n"
                f"Connection: close\r\n\r\n"
            ).encode("ascii") + body
            code, data = self._raw_http_request(port, req)
            self.assertEqual(code, 200)
            self.assertEqual(data["power"], "off")
            self.assertEqual(data["changed"], True)
            self.assertTrue(any(op == "destroy" for op, _ in ctrl.calls))
        finally:
            self._stop_server(server, thread)

    def test_dual_content_length_and_transfer_encoding_returns_400(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Content-Length: 5\r\n"
                f"Transfer-Encoding: chunked\r\n"
                f"Connection: close\r\n\r\n"
                f"0\r\n\r\n"
            ).encode("ascii")
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 400)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_duplicate_content_length_returns_400(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Content-Length: 2\r\n"
                f"Content-Length: 2\r\n"
                f"Connection: close\r\n\r\n"
                f"ok"
            ).encode("ascii")
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 400)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_malformed_chunk_size_returns_400(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Transfer-Encoding: chunked\r\n"
                f"Connection: close\r\n\r\n"
                f"zzzz\r\n"
            ).encode("ascii")
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 400)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_unsupported_transfer_encoding_returns_501(self) -> None:
        server, ctrl, thread, port = self._start_server()
        try:
            req = (
                f"POST /v1/nodes/front-a/off HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{port}\r\n"
                f"Authorization: Bearer {self.TOKEN}\r\n"
                f"Transfer-Encoding: gzip\r\n"
                f"Connection: close\r\n\r\n"
            ).encode("ascii")
            code, _ = self._raw_http_request(port, req)
            self.assertEqual(code, 501)
            self.assertEqual(ctrl.calls, [])
        finally:
            self._stop_server(server, thread)

    def test_per_node_lock_serializes_concurrent_requests(self) -> None:
        ctrl = FakeVirsh({"front-a": "running", "front-b": "running"})
        ctrl.destroy_delay = 0.15
        server, _, thread, port = self._start_server(controller=ctrl)
        results: list[tuple[int, dict]] = []
        res_lock = threading.Lock()

        def worker() -> None:
            res = self._request(port, "POST", "/v1/nodes/front-a/off", token=self.TOKEN)
            with res_lock:
                results.append(res)

        try:
            t1 = threading.Thread(target=worker)
            t2 = threading.Thread(target=worker)
            t1.start()
            t2.start()
            t1.join(timeout=5)
            t2.join(timeout=5)

            self.assertEqual(len(results), 2)
            self.assertEqual([r[0] for r in results], [200, 200])
            self.assertEqual(sorted(r[1]["changed"] for r in results), [False, True])
            self.assertEqual(ctrl.max_concurrent_by_node.get("front-a", 0), 1)
        finally:
            self._stop_server(server, thread)


if __name__ == "__main__":
    unittest.main()
