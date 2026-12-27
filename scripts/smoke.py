"""Run via smoke.sh, with a temporary CPA instance per scenario. Python 3.9+."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import runpy
import secrets
import shutil
import socket
import subprocess
import tempfile
import threading
import time


PLUGIN = "provider-rate-limiter"
SETTINGS = f"/v0/management/plugins/{PLUGIN}/settings"
MODEL = "rpm-sample"
LOCAL = "127.0.0.1"
PRIMARY = "openai-compatible-primary"


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


class Mock(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, result, status=200):
        data = json.dumps(result).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.headers.get("x-goog-api-key") == self.server.gemini_key:
            if self.path.endswith(":countTokens"):
                self.server.hits.append("count")
                return self.reply({"totalTokens": 7})
            if self.path.endswith(":generateContent"):
                self.server.hits.append("generate")
                return self.reply({"candidates": [{"content": {"role": "model", "parts": [{"text": "ok"}]},
                                                   "finishReason": "STOP"}]})
        alias = self.server.aliases.get(self.headers.get("Authorization"))
        if alias and self.path == "/v1/images/generations":
            self.server.hits.append(alias)
            return self.reply({"created": int(time.time()), "data": [{"b64_json": "bW9jaw=="}]})
        if not alias or self.path != "/v1/chat/completions":
            self.send_error(400)
            return
        self.server.hits.append(alias)
        if alias in self.server.failures:
            return self.reply({"error": {"message": "mock upstream error", "code": "mock_error"}},
                              self.server.failures[alias])
        result = {"id": "chatcmpl-mock", "created": int(time.time()), "model": MODEL,
                  "object": "chat.completion", "choices": [{"index": 0, "finish_reason": "stop",
                  "message": {"role": "assistant", "content": "ok"}}],
                  "usage": {"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3}}
        if body.get("tools"):
            func = body["tools"][0]["function"]["name"]
            result["choices"][0].update(finish_reason="tool_calls", message={
                "role": "assistant", "content": None, "tool_calls": [{"id": "call_mock", "type": "function",
                "function": {"name": func, "arguments": "{}"}}]})
        if body.get("stream"):
            result["object"] = "chat.completion.chunk"
            result["choices"][0]["delta"] = result["choices"][0].pop("message")
            data = ("data: " + json.dumps(result) + "\n\ndata: [DONE]\n\n").encode()
            content_type = "text/event-stream"
        else:
            data = json.dumps(result).encode()
            content_type = "application/json"
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class Client:
    def __init__(self):
        self.admin = secrets.token_hex(24)
        self.keys = ["sk-" + secrets.token_hex(16) for _ in range(2)]

    def request(self, path, *, method="GET", body=None, key=None, session=None):
        conn = http.client.HTTPConnection(LOCAL, 19276, timeout=10)
        headers = {"Authorization": "Bearer " + (key or self.admin), "Content-Type": "application/json"}
        if session:
            headers["X-Session-ID"] = session
        try:
            conn.request(method, path, json.dumps(body) if body is not None else None, headers)
            reply = conn.getresponse()
            return reply.status, reply.headers, reply.read()
        finally:
            conn.close()

    def management(self, path, method="GET", body=None):
        code, _, data = self.request(path, method=method, body=body)
        assert code == 200, (method, path, code)
        return json.loads(data)

    def plugin(self):
        plugins = self.management("/v8/management/plugins")["plugins"]
        return next((p for p in plugins if p["id"] == PLUGIN), {})

    def chat(self, session=None, key=0, stream=False, model=MODEL):
        session = session or secrets.token_hex(12)
        body = {"model": model, "messages": [{"role": "user", "content": session}], "stream": stream}
        status, headers, data = self.request("/v1/chat/completions", method="POST", body=body,
                                            key=self.keys[key], session=session)
        if status == 429:
            assert b"provider_rate_limit_exceeded" in data, "429 did not originate from the limiter"
            assert 1 <= int(headers["Retry-After"]) <= 60, "invalid Retry-After"
        elif status == 200:
            if stream:
                assert b'"ok"' in data and b"[DONE]" in data, "incomplete mock SSE response"
            else:
                assert json.loads(data)["choices"][0]["message"]["content"] == "ok"
        return status


@contextmanager
def host(cpa, library, weights, rpm, *, reserve=False, restricted=False, usd=False, key_rpm=100):
    client = Client()
    with tempfile.TemporaryDirectory(prefix="cpa-smoke-") as work, \
            http.server.ThreadingHTTPServer((LOCAL, 0), Mock) as mock:
        root = Path(work)
        (root / "auth").mkdir()
        dest = root / "plugins/linux/amd64"
        dest.mkdir(parents=True)
        if library:
            shutil.copyfile(library, dest / (PLUGIN + ".so"))
        mock.aliases, mock.hits, mock.failures = {}, [], {}
        mock.gemini_key = secrets.token_hex(16)
        client.failures = mock.failures

        def group(name, priority, accounts):
            keys = []
            for alias, weight in accounts.items():
                secret = secrets.token_hex(16)
                mock.aliases["Bearer " + secret] = alias
                keys.append({"api-key": secret, "weight": weight})
            return {"name": name, "priority": priority, "keys": keys,
                    "base-url": f"http://{LOCAL}:{mock.server_port}/v1",
                    "models": [{"name": m, "alias": m} for m in (MODEL, MODEL + "-other")] +
                              [{"name": "mock-image", "alias": "mock-image", "image": True}]}

        groups = [group("primary", 10, weights)]
        if reserve:
            groups.append(group("reserve", 1, {"E": 1}))
        cfg = {"config-version": 8, "server": {"host": LOCAL, "port": 19276},
               "management": {"secret-key": client.admin, "disable-control-panel": True,
                              "disable-auto-update-panel": True},
               "access": {"api-keys": client.keys}, "oauth": {"auth-dir": str(root / "auth")},
               "routing": {"strategy": "weighted-round-robin", "session-affinity": True,
                           "retry": {"request-retry": 0, "max-retry-credentials": 0, "max-retry-interval": 0}},
               "api-keys": {"openai-compatibility": groups,
                            "gemini": [{"name": "remote", "base-url": f"http://{LOCAL}:{mock.server_port}",
                                        "keys": [{"api-key": mock.gemini_key}],
                                        "models": [{"name": "gemini-rpm", "alias": "gemini-rpm"}]}]},
               "plugins": {"enabled": bool(library), "dir": str(root / "plugins"),
                           "configs": {PLUGIN: {"enabled": True, "priority": 100, "default_rpm": rpm}}}}
        config = root / "config.yaml"
        config.write_text(json.dumps(cfg), encoding="utf8")
        env = {"HOME": work, "TMPDIR": work, "PATH": "/usr/bin:/bin", "GOMAXPROCS": "1"}
        if restricted:
            rid = hashlib.sha256(client.keys[0].encode()).hexdigest()
            rules = {rid: {"ID": rid, "Enabled": True, "Providers": [PRIMARY], "Mode": "allow",
                           "Models": [MODEL], "RPM": key_rpm, "TPM": 1000000, "USD": 100 if usd else 0}}
            (root / "rules.json").write_text(json.dumps(rules), encoding="utf8")
            env["CPA_RULES_FILE"] = str(root / "rules.json")

        proc = None

        def stop():
            if proc is not None:
                proc.terminate()
                try:
                    proc.wait(timeout=6)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()

        def restart():
            nonlocal proc
            stop()
            proc = subprocess.Popen([str(cpa), "-config", str(config), "-local-model"], cwd=root, env=env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
            deadline = time.monotonic() + 25
            while time.monotonic() < deadline:
                assert proc.poll() is None, "isolated CPA exited at startup"
                try:
                    code, _, payload = client.request("/v1/models", key=client.keys[0])
                    if code == 200 and MODEL.encode() in payload:
                        if not library or client.plugin().get("effective_enabled"):
                            break
                except OSError:
                    pass
                time.sleep(.1)
            else:
                raise AssertionError("CPA models or plugin not ready")
            if library:
                info = client.plugin()
                assert info["registered"] and not info["fused"]
                assert info["artifact_sha256"] == sha256(library), "loaded the wrong library"

        client.restart = restart
        threading.Thread(target=mock.serve_forever, daemon=True).start()
        try:
            restart()
            start = time.monotonic()
            yield client, mock.hits
            assert time.monotonic() - start < 60, "scenario exceeded one RPM window"
            if library:
                assert not client.plugin()["fused"]
        finally:
            stop()
            mock.shutdown()


def protocols(cpa, library, fork, baseline):
    for artifact in filter(None, [baseline, library]):
        for model in (MODEL, "gemini-rpm"):
            for count_first in (True, False):
                with host(cpa, artifact, {"A": 1}, 1) as (client, hits):
                    paths = ["/v1/messages/count_tokens", "/v1/chat/completions"]
                    if not count_first:
                        paths.reverse()
                    body = {"model": model, "messages": [{"role": "user", "content": "hello"}]}
                    responses = [client.request(path, method="POST", body=body, key=client.keys[0])
                                 for path in paths]
                    codes = [response[0] for response in responses]
                    assert codes == [200, 429], (model, paths, codes, hits)
                    if count_first:
                        assert json.loads(responses[0][2])["input_tokens"] > 0
                        assert hits == ([] if model == MODEL else ["count"]), hits
                    else:
                        assert hits == (["A"] if model == MODEL else ["generate"]), hits
            print("PASS count_tokens both orders", "local" if model == MODEL else "remote",
                  "baseline" if artifact == baseline else "new")

    with host(cpa, library, {"A": 1}, 4) as (client, hits):
        def post(path, **args):
            status, _, data = client.request("/v1/" + path, method="POST", body=args, key=client.keys[0])
            assert status == 200, (path, status, hits)
            return data

        assert json.loads(post("responses", model=MODEL, input="hello"))["output"]
        assert b"response.completed" in post("responses", model=MODEL, input="hello", stream=True)
        result = post("chat/completions", model=MODEL, messages=[{"role": "user", "content": "hello"}],
                      tools=[{"type": "function", "function": {"name": "mock_tool", "parameters": {"type": "object"}}}])
        assert json.loads(result)["choices"][0]["message"]["tool_calls"][0]["function"]["name"] == "mock_tool"
        img = post("images/generations", model="mock-image", prompt="test")
        assert json.loads(img)["data"][0]["b64_json"] == "bW9jaw=="
        assert client.chat() == 429 and hits == ["A"] * 4
        print("PASS Responses HTTP/SSE, tool calls and image forwarding share one quota")
    runpy.run_path(str(Path(__file__).with_name("smoke_ws.py")))["run"](host, cpa, library, MODEL, fork)


def errors(cpa, library):
    for status in (500, 429):
        with host(cpa, library, {"A": 1}, 1, reserve=True) as (client, hits):
            client.failures["A"] = status
            assert client.chat() == 200 and hits == ["A", "E"], (status, hits)
            client.failures.clear()
            # A failed on the first model. A different model still shares its admission.
            assert client.chat(model=MODEL + "-other") == 429 and hits == ["A", "E"], hits
            print("PASS upstream", status, "charged once, retry used reserve")
        with host(cpa, library, {"A": 1}, 1, reserve=True) as (client, hits):
            assert [client.chat(), client.chat()] == [200, 200] and hits == ["A", "E"]
            client.management(SETTINGS, "PUT", {"default_rpm": 1, "providers": {PRIMARY: 2}})
            client.failures["A"] = status
            code, _, data = client.request("/v1/chat/completions", method="POST", key=client.keys[0],
                                          body={"model": MODEL, "messages": [{"role": "user", "content": "error"}]})
            assert code == status and b"mock upstream error" in data and hits == ["A", "E", "A"], (code, hits)
            print("PASS upstream", status, "preserved when reserve exhausted")


def run(cpa, library, fork=False, baseline=None, usd=False):
    print("CPA SHA256", sha256(cpa), "plugin SHA256", sha256(library))
    weights = {"A": 3, "B": 1}
    groups = [("disabled", None), ("new", library)]
    if baseline:
        print("baseline SHA256", sha256(baseline))
        groups.insert(1, ("baseline", baseline))
    for name, artifact in groups:
        with host(cpa, artifact, weights, 20) as (client, hits):
            if name == "baseline":
                assert client.plugin()["metadata"]["version"] == "0.4.2"
            assert [client.chat() for _ in range(8)] == [200] * 8
            assert len(hits) == 8, hits
            print(name, "weighted routing", dict(Counter(hits)))
            if name != "baseline":
                assert Counter(hits) == {"A": 6, "B": 2}
        with host(cpa, artifact, {"A": 150, "B": 60, "C": 20, "D": 50}, 30) as (client, hits):
            assert [client.chat() for _ in range(28)] == [200] * 28 and len(hits) == 28
            print(name, "four-account weighted routing", dict(Counter(hits)))
            if name != "baseline":
                assert Counter(hits) == {"A": 15, "B": 6, "C": 2, "D": 5}

    for stream in (False, True):
        with host(cpa, library, {"A": 1}, 1, reserve=True) as (client, hits):
            assert [client.chat("same", stream=stream) for _ in range(3)] == [200, 200, 429]
            assert hits == ["A", "E"], hits
            print("PASS credential failover and exhaustion", "SSE" if stream else "HTTP", hits)

    with host(cpa, library, weights, 10) as (client, hits):
        assert [client.chat("sticky") for _ in range(11)] == [200] * 11
        assert len(hits) == 11 and len(set(hits[:10])) == 1 and hits[10] != hits[0], hits
        print("PASS affinity until limited", hits)

    for restricted in ([False, True] if fork else [False]):
        with host(cpa, library, {"A": 150, "B": 60, "C": 20, "D": 50, "Z": 0}, 10,
                  reserve=True, restricted=restricted, usd=usd) as (client, hits):
            assert [client.chat() for _ in range(40)] == [200] * 40
            assert Counter(hits) == dict.fromkeys("ABCD", 10), Counter(hits)
            if restricted:
                before = client.management("/v8/management/key-policies")
                assert client.chat() == 429 and "E" not in hits
                after = client.management("/v8/management/key-policies")
                rid = hashlib.sha256(client.keys[0].encode()).hexdigest()
                assert after["rpmUsed"][rid] == 41
                assert after["tpmPending"][rid] == 0 and after["tpmUsed"][rid] == before["tpmUsed"][rid]
                if usd:
                    assert not after["usdBlocked"] and not after["usdPending"].get(rid)
                    assert after["usdUsed"][rid] == before["usdUsed"][rid] > 0
                    print("PASS USD charged on success, reservation released on refusal")
                assert client.chat(key=1) == 200 and hits[-1] == "E"
                print("PASS scoped key cannot borrow reserve, RPM charged once and TPM released")
            else:
                assert [client.chat() for _ in range(11)] == [200] * 10 + [429]
                assert hits[40:] == ["E"] * 10, Counter(hits)
                print("PASS reserve 41-50, 429 on 51", dict(Counter(hits)))

    with host(cpa, library, {"A": 1}, 10) as (client, hits):
        gate = threading.Barrier(12, timeout=10)

        def attempt(i):
            gate.wait()
            return client.chat(key=i % 2, model=MODEL + ("-other" if i % 3 else ""))

        with ThreadPoolExecutor(12) as pool:
            statuses = Counter(pool.map(attempt, range(12)))
        assert statuses == {200: 10, 429: 2} and hits == ["A"] * 10, (statuses, len(hits))
        print("PASS concurrent limit shared by two keys and two models")

    with host(cpa, library, {"A": 1}, 10) as (client, hits):
        menu = client.plugin()["menus"][0]["path"]
        status, _, data = client.request(menu)
        assert status == 200 and b"<html" in data.lower(), "missing or escaped HTML menu"
        assert client.management(SETTINGS)["default_rpm"] == 10
        settings = {"default_rpm": 10, "providers": {PRIMARY: 1}, "auths": {}}
        client.management(SETTINGS, "PUT", settings)
        assert client.request(SETTINGS, method="PUT", body={"default_rpm": -1})[0] == 400
        assert client.management(SETTINGS)["providers"] == {PRIMARY: 1}
        assert [client.chat() for _ in range(2)] == [200, 429] and hits == ["A"]
        settings["providers"][PRIMARY] = 0
        client.management(SETTINGS, "PUT", settings)
        assert client.chat() == 200 and hits == ["A", "A"]
        print("PASS menu, settings, negative limit rejection, provider override and explicit zero")
        # Follow the menu's persistent PATCH and live PUT, then reopen the same temporary config.
        settings["providers"][PRIMARY] = 1
        client.management(SETTINGS.replace("/settings", "/config"), "PATCH", settings)
        client.management(SETTINGS, "PUT", settings)
        assert client.chat() == 429 and len(hits) == 2
        client.restart()
        assert client.management(SETTINGS)["providers"] == {PRIMARY: 1}
        assert [client.chat(), client.chat()] == [200, 429] and len(hits) == 3
        print("PASS persisted limits and fresh window after restart")

    if fork:
        with host(cpa, library, {"A": 1}, 2, restricted=True, key_rpm=1) as (client, hits):
            assert client.chat() == 200
            code, _, data = client.request("/v1/chat/completions", method="POST", key=client.keys[0],
                                          body={"model": MODEL, "messages": [{"role": "user", "content": "ok"}]})
            assert code == 429 and b"provider_rate_limit" not in data
            assert client.chat(key=1) == 200 and hits == ["A", "A"]
            print("PASS ingress RPM rejects before credential admission")
        with host(cpa, library, {"A": 1}, 1, restricted=True, usd=usd) as (client, hits):
            status, _, _ = client.request("/v1/messages/count_tokens", method="POST", key=client.keys[0],
                                          body={"model": MODEL, "messages": [{"role": "user", "content": "count"}]})
            assert status == 200 and hits == []
            policies = client.management("/v8/management/key-policies")
            rid = hashlib.sha256(client.keys[0].encode()).hexdigest()
            for entry in ("rpmUsed", "tpmUsed", "tpmPending", "usdUsed", "usdPending"):
                assert not policies[entry].get(rid), entry
            assert client.chat() == 429 and hits == []
            print("PASS count_tokens exempt at ingress, counted by credential")
    errors(cpa, library)
    protocols(cpa, library, fork, baseline)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cpa", type=Path)
    parser.add_argument("plugin", type=Path)
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--fork", action="store_true", help="also test the local Key policy extension")
    parser.add_argument("--usd", action="store_true", help="use a preinstalled mock price feed for rpm-sample")
    args = parser.parse_args()
    if args.usd and not args.fork:
        parser.error("--usd requires --fork")
    if not __debug__ or [name for _, name in socket.if_nameindex()] != ["lo"]:
        raise SystemExit("Run smoke.sh with assertions enabled and only the loopback interface")
    os.umask(0o077)
    run(args.cpa.resolve(strict=True), args.plugin.resolve(strict=True), args.fork, args.baseline, args.usd)
