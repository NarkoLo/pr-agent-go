#!/usr/bin/env python3
"""Run the built CLI against a disposable loopback Gitea and a scripted model."""

import argparse
import base64
import contextlib
import hashlib
import hmac
import json
import os
import secrets
import socket
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

GO = "package fixture\n\nfunc run() error {\n\treturn nil\n}\n\nfunc cleanup() error { return nil }\n"
JAVA = "class Service {\n    void close() {}\n}\n"
TEST_REPO = "/repos/author/review-fixture"


def run(command, *, cwd=None, env=None, stdin=None):
    result = subprocess.run(command, cwd=cwd, env=env, input=stdin, capture_output=True, timeout=25)
    if result.returncode:
        detail = result.stderr.decode(errors="replace").strip()
        raise RuntimeError(f"{Path(command[0]).name} failed: {detail}")
    return result.stdout.decode(errors="replace")


def http(base, route, token=None, *, method="GET", data=None, basic=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "token " + token
    if basic:
        headers["Authorization"] = "Basic " + base64.b64encode(basic.encode()).decode()
    raw = json.dumps(data).encode() if data is not None else None
    request = urllib.request.Request(base + "/api/v1" + route, raw, headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=8) as response:
            body = response.read()
            return json.loads(body) if body else None
    except urllib.error.HTTPError as error:
        details = error.read().decode(errors="replace")
        raise RuntimeError(f"Gitea {method} {route}: HTTP {error.code} {details}") from error


class Model(BaseHTTPRequestHandler):
    calls = 0

    def log_message(self, *_):
        pass

    def do_POST(self):
        try:
            assert self.path == "/v1/chat/completions"
            assert self.headers["Authorization"] == "Bearer local-fixture"
            incoming = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            system, user = incoming["messages"]
            system = system["content"]
            data = json.loads(user["content"])
            type(self).calls += 1
            if "Select up to five applicable labels" in system:
                assert "bug" in data["labels"]
                output = {"labels": ["bug"]}
            elif "Propose a concise PR title" in system:
                output = {"title": "Handle resource cleanup", "description": "Fixture description."}
            elif "candidate issues" in system:
                output = {"issues": [data["candidates"][0]["number"]]}
            elif "Return only JSON" in system:
                assert data["repository_instructions"] == "Check cleanup and errors."
                assert data["diff"].startswith("diff --git ")
                if "commit_messages" in data:
                    assert any("Change Go and Java source" in message for message in data["commit_messages"])
                    assert {test["path"] for test in data["related_test_files"]} == {"main_test.go"}
                findings = []
                if "main.go" in data["diff"]:
                    assert "For Go" in system
                    findings.append({"path": "main.go", "line": 4, "title": "Handle cleanup errors",
                                     "detail": "Return the cleanup error to the caller."})
                if "Service.java" in data["diff"]:
                    assert "For Java" in system
                    findings.append({"path": "Service.java", "line": 2, "title": "Restore cleanup",
                                     "detail": "Release the owned resource before leaving."})
                assert {source["path"] for source in data["head_source_files"]} == {
                    item["path"] for item in findings
                }
                output = {"summary": "Review of the fixture.", "findings": findings}
            else:
                output = "Fixture answer."
            content = output if isinstance(output, str) else json.dumps(output)
            result = {"choices": [{"message": {"content": content}, "finish_reason": "stop"}]}
            raw = json.dumps(result).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        except (AssertionError, KeyError, ValueError, IndexError) as error:
            self.send_error(400, str(error) or "model request failed validation")


def wait_for_gitea(base, server, log):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if server.poll() is not None:
            break
        try:
            return http(base, "/version")["version"]
        except (OSError, urllib.error.URLError):
            time.sleep(0.1)
    raise RuntimeError(f"Gitea did not start:\n{log.read_text()[-3500:]}")


def seed_repo(root, base, author):
    work = root / "work"
    env = os.environ.copy()
    auth = base64.b64encode(f"author:{author}".encode()).decode()
    env.update(GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="http.extraHeader",
               GIT_CONFIG_VALUE_0="Authorization: Basic " + auth)
    remote = base + "/author/review-fixture.git"
    run(["git", "clone", "--quiet", "--branch", "main", remote, str(work)], cwd=root, env=env)
    run(["git", "config", "user.email", "author@example.test"], cwd=work)
    run(["git", "config", "user.name", "fixture author"], cwd=work)
    (work / "main.go").write_text(GO)
    (work / "main_test.go").write_text("package fixture\n\nimport \"testing\"\n\nfunc TestRun(t *testing.T) {}\n")
    (work / "Service.java").write_text(JAVA)
    (work / ".pr_agent.toml").write_text('[pr_reviewer]\nextra_instructions = "Check cleanup and errors."\n')
    run(["git", "add", "."], cwd=work)
    run(["git", "commit", "-qm", "Base files"], cwd=work)
    run(["git", "push", "-q", remote, "main"], cwd=work, env=env)
    run(["git", "checkout", "-qb", "feature"], cwd=work)
    (work / "main.go").write_text(GO.replace("\treturn nil", "\t_ = cleanup()\n\treturn nil"))
    changed_java = JAVA.replace("void close() {}", "void close() { throw new IllegalStateException(); }")
    (work / "Service.java").write_text(changed_java)
    run(["git", "add", "."], cwd=work)
    run(["git", "commit", "-qm", "Change Go and Java source"], cwd=work)
    run(["git", "push", "-q", remote, "feature"], cwd=work, env=env)
    return work, remote, env


def create_account(base, gitea, env, config, login, scopes):
    password = secrets.token_urlsafe(24)
    command = [gitea, "--config", str(config), "admin", "user", "create", "--username", login,
               "--password", password, "--email", login + "@example.test",
               "--must-change-password=false"]
    if login == "author":
        command.append("--admin")
    run(command, env=env)
    token = http(base, f"/users/{login}/tokens", method="POST",
                 basic=login + ":" + password, data={"name": "local-fixture", "scopes": scopes})
    return token["sha1"]


def smoke(root, base, author, reviewer, agent, model):
    options = {"name": "review-fixture", "private": True, "default_branch": "main", "auto_init": True}
    http(base, "/user/repos", author, method="POST", data=options)
    http(base, TEST_REPO + "/collaborators/reviewer", author, method="PUT", data={"permission": "write"})
    http(base, TEST_REPO + "/labels", author, method="POST", data={"name": "bug", "color": "cc1122"})
    work, remote, git_env = seed_repo(root, base, author)
    pr = http(base, TEST_REPO + "/pulls", author, method="POST",
              data={"base": "main", "head": "feature", "title": "Review Go and Java", "body": "Author notes."})
    number = pr["number"]
    pull = TEST_REPO + f"/pulls/{number}"
    pr_url = base + f"/author/review-fixture/pulls/{number}"
    env = {
        "GITEA_URL": base, "GITEA_TOKEN": reviewer, "CHANGE_URL": pr_url,
        "OPENAI_BASE_URL": f"http://127.0.0.1:{model.server_port}/v1",
        "OPENAI_API_KEY": "local-fixture", "OPENAI_MODEL": "fixture",
    }
    run([agent, "review", "--dry-run", "--commit-context", "--test-context-bytes=4096"], env=env)
    run([agent, "review"], env=env)
    reviews = http(base, pull + "/reviews", author)
    assert len(reviews) == 1 and reviews[0]["state"] == "COMMENT", reviews
    comments = http(base, pull + f'/reviews/{reviews[0]["id"]}/comments', author)
    assert {item["path"] for item in comments} == {"main.go", "Service.java"}, comments

    run([agent, "review"], env=env)
    assert len(http(base, pull + "/reviews", author)) == 1, "duplicate inline review"
    count = Model.calls
    run([agent, "review", "--incremental"], env=env)
    assert Model.calls == count, "identical checkpoint triggered inference"

    updated_java = "class Service {\n    void close() { throw new UnsupportedOperationException(); }\n}\n"
    (work / "Service.java").write_text(updated_java)
    run(["git", "add", "Service.java"], cwd=work)
    run(["git", "commit", "-qm", "Update Java only"], cwd=work)
    run(["git", "push", "-q", remote, "feature"], cwd=work, env=git_env)
    head = run(["git", "rev-parse", "HEAD"], cwd=work).strip()
    for _ in range(60):
        if http(base, pull, author)["head"]["sha"] == head:
            break
        time.sleep(0.1)
    payload = json.dumps({"action": "synchronized", "pull_request": {"number": number, "head": {"sha": head}},
                          "repository": {"full_name": "author/review-fixture"}}).encode()
    signature = hmac.new(b"fixture-secret", payload, hashlib.sha256).hexdigest()
    run([agent, "event", "--event=pull_request_sync", "--review-on-sync", "--payload=-"],
        env=env | {"GITEA_WEBHOOK_SECRET": "fixture-secret", "GITEA_WEBHOOK_SIGNATURE": signature},
        stdin=payload)
    reviews = http(base, pull + "/reviews", author)
    incremental = next(r for r in reviews if r["commit_id"] == head)
    assert incremental["comments_count"] == 1, incremental

    run([agent, "generate_labels"], env=env)
    labels = http(base, TEST_REPO + f"/issues/{number}/labels", author)
    assert [label["name"] for label in labels] == ["bug"], labels
    run([agent, "describe", "--update-description", "--update-title"], env=env)
    described = http(base, pull, author)
    assert described["body"].startswith("Author notes.\n\n<!-- pr-agent-go:description:start -->")
    assert described["title"] == "Handle resource cleanup", described["title"]

    issue = http(base, TEST_REPO + "/issues", author, method="POST", data={"title": "Cleanup error"})
    other = http(base, TEST_REPO + "/issues", author, method="POST", data={"title": "Cleanup error in Java"})
    text = run([agent, "similar_issue", "--dry-run", "--issue-url",
                base + f'/author/review-fixture/issues/{issue["number"]}'], env=env)
    assert f'#{other["number"]}' in text, text


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--gitea", required=True, type=Path)
    parser.add_argument("--agent", required=True, type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="pr-agent-gitea-smoke-") as name, contextlib.ExitStack() as stack:
        root = Path(name)
        with socket.socket() as port:
            port.bind(("127.0.0.1", 0))
            port_number = port.getsockname()[1]
        base = f"http://127.0.0.1:{port_number}"
        config = root / "app.ini"
        config.write_text(f"""
RUN_USER = {os.environ["USER"]}
RUN_MODE = prod
[database]
DB_TYPE = sqlite3
PATH = {root}/gitea.db
[repository]
ROOT = {root}/repos
[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = {port_number}
ROOT_URL = {base}/
DISABLE_SSH = true
APP_DATA_PATH = {root}/data
[security]
INSTALL_LOCK = true
SECRET_KEY = {secrets.token_hex(24)}
[service]
DISABLE_REGISTRATION = true
[log]
LEVEL = Warn
""")
        env = os.environ | {"GITEA_WORK_DIR": name, "GOTELEMETRY": "off", "GOMAXPROCS": "4"}
        log = root / "gitea.log"
        output = stack.enter_context(log.open("w"))
        gitea, agent = str(args.gitea.resolve()), str(args.agent.resolve())
        server = subprocess.Popen([gitea, "--config", str(config), "web"], cwd=root, env=env,
                                  stdout=output, stderr=subprocess.STDOUT)
        def stop_gitea():
            if server.poll() is None:
                server.terminate()
                try:
                    server.wait(timeout=8)
                except subprocess.TimeoutExpired:
                    server.kill()
                    server.wait(timeout=3)
        stack.callback(stop_gitea)
        version = wait_for_gitea(base, server, log)
        author = create_account(base, gitea, env, config, "author", ["all"])
        reviewer = create_account(base, gitea, env, config, "reviewer",
                                  ["write:repository", "write:issue", "read:user"])
        model = stack.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), Model))
        threading.Thread(target=model.serve_forever, daemon=True).start()
        stack.callback(model.shutdown)
        smoke(root, base, author, reviewer, agent, model)
        print(f"Gitea {version} passed Go/Java inline, dedup, incremental webhook, labels, describe, and similar_issue")


if __name__ == "__main__":
    main()
