"""Minimal, local-only Responses WebSocket probe for smoke.py."""

import base64
import hashlib
from http.client import parse_headers
import json
import secrets
import socket


def upgrade(sock, reader, key, expected):
    nonce = base64.b64encode(secrets.token_bytes(16))
    sock.sendall(b"GET /v1/responses HTTP/1.1\r\nHost: 127.0.0.1:19276\r\n"
                 b"Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n"
                 b"Sec-WebSocket-Key: " + nonce + b"\r\nAuthorization: Bearer " + key.encode() + b"\r\n\r\n")
    status = int(reader.readline().split()[1])
    headers = parse_headers(reader)
    assert status == expected, ("WebSocket handshake", status, expected)
    if status == 101:
        accept = hashlib.sha1(nonce + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest()
        assert headers["Sec-WebSocket-Accept"] == base64.b64encode(accept).decode()


def send(sock, opcode, data):
    mask = secrets.token_bytes(4)
    size = bytes([128 + len(data)]) if len(data) < 126 else b"\xfe" + len(data).to_bytes(2, "big")
    sock.sendall(bytes([128 + opcode]) + size + mask + bytes(x ^ mask[i % 4] for i, x in enumerate(data)))


def turn(sock, reader, model, number):
    event = {"type": "response.create", "model": model,
             "input": [{"type": "message", "role": "user", "content": f"turn {number}"}]}
    send(sock, 1, json.dumps(event).encode())
    for _ in range(64):
        head = reader.read(2)
        assert len(head) == 2, "WebSocket closed before the terminal event"
        opcode, size = head
        assert size < 128, "masked server frame"
        if size >= 126:
            size = int.from_bytes(reader.read(2 if size == 126 else 8), "big")
        assert size <= 1 << 20
        payload = reader.read(size)
        if opcode == 0x89:
            send(sock, 10, payload)
            continue
        assert opcode == 0x81, ("expected small unfragmented text event", opcode)
        message = json.loads(payload)
        if message["type"] in ("response.completed", "error", "response.failed"):
            return message
    raise AssertionError("no terminal WebSocket event")


def run(host, cpa, library, model, fork=False):
    addr = ("127.0.0.1", 19276)
    with host(cpa, library, {"A": 1}, 2, restricted=fork) as (client, hits):
        if fork:
            with socket.create_connection(addr, timeout=10) as sock, sock.makefile("rb") as reader:
                upgrade(sock, reader, client.keys[0], 403)
            assert not hits
            print("PASS restricted Key denied at WebSocket handshake")
        with socket.create_connection(addr, timeout=10) as sock, sock.makefile("rb") as reader:
            upgrade(sock, reader, client.keys[1], 101)
            for number in (1, 2):
                reply = turn(sock, reader, model, number)
                assert reply["type"] == "response.completed", (number, reply["type"], reply.get("status"))
                assert hits == ["A"] * number, hits
            reply = turn(sock, reader, model, 3)
            assert reply["type"] == "error" and reply.get("status") == 429, (reply["type"], reply.get("status"))
            assert hits == ["A", "A"], hits
            print("PASS Responses WebSocket two turns, 429 on third turn")
