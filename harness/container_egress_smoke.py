#!/usr/bin/env python3
"""Verify the container launcher with two allowed endpoints and one local trap."""

import contextlib
import os
import ssl
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


class Endpoint(BaseHTTPRequestHandler):
    calls = 0
    location = ""
    expected_host = ""

    def log_message(self, *_):
        pass

    def do_GET(self):
        endpoint = type(self)
        endpoint.calls += 1
        if endpoint.expected_host and self.headers["Host"] != endpoint.expected_host:
            self.send_error(400, "Host does not match the API base URL")
            return
        self.send_response(302 if endpoint.location else 200)
        if endpoint.location:
            self.send_header("Location", endpoint.location)
        self.send_header("Content-Length", "0")
        self.end_headers()


class Gitea(Endpoint):
    pass


class Model(Endpoint):
    pass


class Unrelated(Endpoint):
    pass


def setup_tls(root):
    cert, key = root / "cert.pem", root / "key.pem"
    subprocess.run(
        ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=git.invalid", "-addext", "subjectAltName=DNS:git.invalid",
         "-keyout", str(key), "-out", str(cert)],
        check=True, capture_output=True, timeout=15,
    )
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    return cert, context


def smoke():
    launcher = Path(__file__).resolve().parents[1] / "run-container.sh"
    with tempfile.TemporaryDirectory(prefix="pr-agent-egress-check-") as name, contextlib.ExitStack() as stack:
        cert, tls_context = setup_tls(Path(name))
        servers = []
        for handler in (Gitea, Model, Unrelated):
            server = stack.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), handler))
            if handler is Gitea:
                server.socket = tls_context.wrap_socket(server.socket, server_side=True)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            stack.callback(server.shutdown)
            servers.append(server)
        gitea, model, unrelated = [server.server_port for server in servers]
        Gitea.expected_host = f"git.invalid:{gitea}"
        Gitea.location = f"http://127.0.0.1:{unrelated}/unrelated"
        env = os.environ | {
            "GITEA_URL": f"https://git.invalid:{gitea}",
            "OPENAI_BASE_URL": f"http://model.invalid:{model}/v1",
            "PR_AGENT_GITEA_IP": "127.0.0.1",
            "PR_AGENT_LLM_IP": "127.0.0.1",
            "PR_AGENT_CA_FILE": str(cert),
            "GITEA_TOKEN": "fixture-gitea",
            "OPENAI_API_KEY": "fixture-llm",
            "OPENAI_MODEL": "fixture",
            "HTTP_PROXY": Gitea.location,
            "HTTPS_PROXY": Gitea.location,
            "ALL_PROXY": Gitea.location,
        }
        blocked = subprocess.run(
            [launcher, "review", "--dry-run", "--pr-url", f"https://git.invalid:{gitea}/org/repo/pulls/123"],
            env=env, text=True, capture_output=True, timeout=25,
        )
        if blocked.returncode == 0 or "HTTP 302" not in blocked.stderr:
            raise RuntimeError(f"unexpected redirect result: {blocked.stderr}")
        bad_base = f"https://mismatch.invalid:{gitea}"
        bad_cert = subprocess.run(
            [launcher, "review", "--dry-run", "--pr-url", bad_base + "/org/repo/pulls/123"],
            env=env | {"GITEA_URL": bad_base}, text=True, capture_output=True, timeout=25,
        )
        if bad_cert.returncode == 0 or "x509" not in bad_cert.stderr:
            raise RuntimeError(f"unexpected TLS result: {bad_cert.stderr}")
        if (Gitea.calls, Model.calls, Unrelated.calls) != (1, 0, 0):
            raise RuntimeError(f"unexpected endpoint calls: {(Gitea.calls, Model.calls, Unrelated.calls)}")
        print("Pinned Gitea TLS verified; redirect, unrelated proxy and mismatched certificate rejected")


if __name__ == "__main__":
    smoke()
