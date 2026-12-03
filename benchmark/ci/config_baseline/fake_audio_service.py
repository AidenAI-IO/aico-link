#!/usr/bin/env python3
"""Minimal fake audio_service for off-board TTS checks.

Speaks the audio_service wire format (12-byte little-endian prefix: 4-byte
header length, 8-byte payload length; then JSON header and raw payload).
Every op succeeds. PCM written by write_play_chunk is saved per playback
session as a WAV file so a TTS test can be verified without speakers.

Usage: fake_audio_service.py SOCKET_PATH OUTPUT_DIR
"""

import json
import os
import socket
import struct
import sys
import threading
import wave

SOCKET_PATH, OUT_DIR = sys.argv[1], sys.argv[2]
sessions = {}
lock = threading.Lock()
next_id = [1000]


def read_exact(conn, size):
    data = b""
    while len(data) < size:
        chunk = conn.recv(size - len(data))
        if not chunk:
            raise EOFError
        data += chunk
    return data


def send(conn, header):
    body = json.dumps(header).encode()
    conn.sendall(struct.pack("<IQ", len(body), 0) + body)


def finish(session_id):
    with lock:
        state = sessions.pop(session_id, None)
    if not state:
        return
    path = os.path.join(OUT_DIR, f"playback-{session_id}.wav")
    with wave.open(path, "wb") as out:
        out.setnchannels(state["channels"])
        out.setsampwidth(state["bit_width"] // 8)
        out.setframerate(state["sample_rate"])
        out.writeframes(bytes(state["pcm"]))
    with open(os.path.join(OUT_DIR, "events.log"), "a") as log:
        log.write(f"saved {path} bytes={len(state['pcm'])} rate={state['sample_rate']} ch={state['channels']}\n")


def handle(conn):
    with conn:
        while True:
            try:
                header_len, payload_len = struct.unpack("<IQ", read_exact(conn, 12))
                header = json.loads(read_exact(conn, header_len)) if header_len else {}
                payload = read_exact(conn, payload_len) if payload_len else b""
            except (EOFError, OSError, ValueError):
                return
            op = header.get("op")
            with open(os.path.join(OUT_DIR, "events.log"), "a") as log:
                log.write(f"op={op} session={header.get('session_id')} payload={len(payload)} final={header.get('is_final')}\n")
            response = {"status": "OK"}
            if op == "start_playback":
                with lock:
                    next_id[0] += 1
                    session_id = next_id[0]
                    sessions[session_id] = {
                        "sample_rate": header.get("sample_rate") or 16000,
                        "channels": header.get("channels") or 1,
                        "bit_width": header.get("bit_width") or 16,
                        "pcm": bytearray(),
                    }
                response["session_id"] = session_id
            elif op == "write_play_chunk":
                session_id = header.get("session_id")
                with lock:
                    if session_id in sessions:
                        sessions[session_id]["pcm"] += payload
                if header.get("is_final"):
                    finish(session_id)
            elif op == "stop_playback":
                finish(header.get("session_id"))
            elif op in ("health", "get_playback_volume"):
                response.update(playback_active=False, volume=60)
            send(conn, response)


os.makedirs(os.path.dirname(SOCKET_PATH), exist_ok=True)
os.makedirs(OUT_DIR, exist_ok=True)
if os.path.exists(SOCKET_PATH):
    os.unlink(SOCKET_PATH)
server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
server.bind(SOCKET_PATH)
server.listen(16)
while True:
    connection, _ = server.accept()
    threading.Thread(target=handle, args=(connection,), daemon=True).start()
