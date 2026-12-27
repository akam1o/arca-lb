#!/usr/bin/env python3
"""Traffic probe for v0.25 recovery-under-load lab tests.

Runs two probes in parallel against a VIP on the client VM:

* existing: one keep-alive HTTP connection with periodic requests
* new: fresh TCP connections with unique source ports

The probe writes a JSON summary and exits 0 even when failures occur so the
lab driver can validate and publish the counts.
"""

import argparse
import http.client
import json
import random
import signal
import socket
import threading
import time


_port_cursor = random.randint(40000, 46000)


def next_port():
    global _port_cursor
    port = _port_cursor
    _port_cursor += 1
    if _port_cursor > 60999:
        _port_cursor = 40000
    return port


def read_response(sock):
    buf = b""
    while b"\r\n\r\n" not in buf:
        chunk = sock.recv(4096)
        if not chunk:
            raise EOFError("connection closed before response headers")
        buf += chunk
    head, rest = buf.split(b"\r\n\r\n", 1)
    content_length = 0
    for line in head.split(b"\r\n")[1:]:
        if line.lower().startswith(b"content-length:"):
            content_length = int(line.split(b":", 1)[1].strip())
    while len(rest) < content_length:
        chunk = sock.recv(4096)
        if not chunk:
            break
        rest += chunk
    status_line = head.split(b"\r\n")[0].decode()
    status = int(status_line.split()[1])
    body = rest[:content_length].decode(errors="replace").strip()
    return status, body


class UniquePortHTTPConnection(http.client.HTTPConnection):
    def __init__(self, host, port, timeout):
        super().__init__(host, port, timeout=timeout)
        self.local_port = next_port()
        self.actual_local_port = 0

    def connect(self):
        last_error = None
        for _ in range(64):
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.settimeout(self.timeout)
            try:
                sock.bind(("", self.local_port))
            except OSError as exc:
                sock.close()
                last_error = exc
                self.local_port = next_port()
                continue
            try:
                sock.connect((self.host, self.port))
            except OSError:
                sock.close()
                raise
            self.sock = sock
            self.actual_local_port = sock.getsockname()[1]
            return
        raise last_error if last_error is not None else OSError("no local port")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="10.82.0.102")
    parser.add_argument("--port", type=int, default=80)
    parser.add_argument("--duration", type=float, required=True)
    parser.add_argument("--new-interval", type=float, default=0.1)
    parser.add_argument("--existing-interval", type=float, default=0.5)
    parser.add_argument("--timeout", type=float, default=5.0)
    parser.add_argument("--ready-file", required=True)
    parser.add_argument("--output", required=True)
    args = parser.parse_args()

    stop = threading.Event()
    lock = threading.Lock()
    result = {
        "duration_s": args.duration,
        "new_requests": 0,
        "new_failures": 0,
        "existing_requests": 0,
        "existing_failures": 0,
        "backends": {},
        "failure_samples": [],
    }
    ready_new = threading.Event()
    ready_existing = threading.Event()

    started_at = time.monotonic()

    def record_failure(kind, error):
        with lock:
            if len(result["failure_samples"]) < 20:
                result["failure_samples"].append({
                    "kind": kind,
                    "error": error,
                    "at_ms": round((time.monotonic() - started_at) * 1000.0, 1),
                })

    def new_loop():
        while not stop.is_set():
            start = time.monotonic()
            conn = None
            ok = False
            backend = "unknown"
            error = ""
            try:
                conn = UniquePortHTTPConnection(args.host, args.port, args.timeout)
                conn.connect()
                conn.request("GET", "/", headers={"Connection": "close"})
                response = conn.getresponse()
                body = response.read().decode("utf-8", "replace")
                if response.status == 200:
                    ok = True
                    if "backend02" in body:
                        backend = "b2"
                    elif "backend01" in body:
                        backend = "b1"
                    else:
                        backend = body.strip()[:80] or "empty"
                else:
                    error = f"status={response.status}"
            except Exception as exc:  # noqa: BLE001 - record probe failure
                error = f"{type(exc).__name__}: {exc}"
            finally:
                if conn is not None:
                    try:
                        conn.close()
                    except Exception:
                        pass
            with lock:
                result["new_requests"] += 1
                if ok:
                    result["backends"][backend] = result["backends"].get(backend, 0) + 1
                else:
                    result["new_failures"] += 1
            if ok:
                ready_new.set()
            else:
                record_failure("new", error)
            elapsed = time.monotonic() - start
            delay = args.new_interval - elapsed
            if delay > 0:
                stop.wait(delay)

    def existing_loop():
        sock = None
        while not stop.is_set():
            if sock is None:
                try:
                    sock = socket.create_connection(
                        (args.host, args.port), timeout=args.timeout
                    )
                    sock.settimeout(args.timeout)
                except Exception as exc:  # noqa: BLE001
                    sock = None
                    with lock:
                        result["existing_requests"] += 1
                        result["existing_failures"] += 1
                    record_failure("existing-connect", f"{type(exc).__name__}: {exc}")
                    stop.wait(min(0.2, args.existing_interval))
                    continue
            try:
                sock.sendall(
                    b"GET / HTTP/1.1\r\nHost: vip\r\nConnection: keep-alive\r\n\r\n"
                )
                status, _ = read_response(sock)
                if status != 200:
                    raise RuntimeError(f"status={status}")
                with lock:
                    result["existing_requests"] += 1
                ready_existing.set()
            except Exception as exc:  # noqa: BLE001
                with lock:
                    result["existing_requests"] += 1
                    result["existing_failures"] += 1
                record_failure("existing", f"{type(exc).__name__}: {exc}")
                try:
                    sock.close()
                except Exception:
                    pass
                sock = None
            stop.wait(args.existing_interval)
        if sock is not None:
            try:
                sock.close()
            except Exception:
                pass

    threads = [
        threading.Thread(target=new_loop, daemon=True),
        threading.Thread(target=existing_loop, daemon=True),
    ]
    for thread in threads:
        thread.start()
    deadline = time.monotonic() + 10.0
    while time.monotonic() < deadline:
        if ready_new.is_set() and ready_existing.is_set():
            break
        time.sleep(0.05)
    def _stop(*_args):
        stop.set()
    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    with open(args.ready_file, "w") as handle:
        handle.write("ready\n")
    deadline = time.monotonic() + args.duration
    while not stop.is_set() and time.monotonic() < deadline:
        time.sleep(0.05)
    stop.set()
    for thread in threads:
        thread.join(timeout=5)
    with open(args.output, "w") as handle:
        json.dump(result, handle, indent=2, sort_keys=True)
        handle.write("\n")
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    main()
